//go:build ignore

// deploy.go — 把 build/ 里的产物部署到本机的运行位置。
//
// 用法 (不需要先编译它):
//
//	go run deploy.go                # 部署到默认的两个目标 (/data/cmbin 与 ~/bin)
//	go run deploy.go -n             # 预演: 只打印要做什么
//	go run deploy.go -t /tmp/try -mkdir     # 换目标 (可重复给)
//	go run deploy.go -only ssh-wrapper      # 只装其中一个
//
// 与 build.go 成对: 构建和部署都是 `go run <文件>`, 不引入 go 以外的任何运行时。
//
// **只部署两个二进制, 不碰配置。** `ssh-wrapper-config.toml` 里是真实服务器地址与密码,
// 由人手维护在目标目录 (或用 `$SSH_WRAPPER_CONFIG` 指到别处) —— 程序找配置的顺序是
// `$SSH_WRAPPER_CONFIG` → 可执行文件同目录。部署脚本覆盖它等于拿脱敏样例把凭据冲掉,
// 而且不会有任何报错, 所以这里刻意不做。
//
// 比 `cp -a` 多做的三件事, 每件都对着一个真会发生的故障:
//
//  1. **先验一验是不是 Linux x86-64 ELF**。`/data/cmbin` 是各 docker 共享的工具目录,
//     它整棵树会被 `chmdply push --task cmbin` 分发到十几台 CentOS; 装错平台不会在这里
//     报错, 而是跟着扩散出去, 等到远端执行时才炸。
//  2. **换进去而不是写进去** (临时文件 + 原子改名)。目标正在被执行时直接写会 ETXTBSY;
//     更糟的是此刻正好有别的进程在读它, 边写边读会读到半个二进制。改名是原子的,
//     老 inode 上正在跑的进程不受影响。
//  3. **内容相同就不动**。重复部署不改 mtime, 免得"这个二进制到底是哪次构建的"这种
//     问题变得没法回答 —— 而 `/data/cmbin` 的分发恰恰是按内容做差集的。
package main

import (
	"crypto/md5"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// binaries 是要部署的可执行文件名 (build/ 下同名, 落盘也同名)。
var binaries = []string{"ssh-wrapper", "scp-wrapper"}

// defaultTargets —— `/data/cmbin` 是各 docker 约定的共享工具目录 (主), `~/bin` 是本机
// PATH 上的那份 (次)。顺序就是部署顺序。
var defaultTargets = []string{"/data/cmbin", "~/bin"}

// elfMagic 是 ELF header 的魔数。
var elfMagic = []byte{0x7f, 'E', 'L', 'F'}

// skipDirs / skipFiles 是 newestSourceMTime 不看的东西。
// build.go 与 deploy.go 自己不进产物, 改它们不该报"忘了重新构建"。
var (
	skipDirs  = map[string]bool{".git": true, "build": true, "backup": true, ".venv": true}
	skipFiles = map[string]bool{"build.go": true, "deploy.go": true}
)

// ---------------------------------------------------------------------------
// 输出 (与 build.go 同一套记号)
// ---------------------------------------------------------------------------

var useColor = func() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}()

func c(code, text string) string {
	if !useColor {
		return text
	}
	return "\033[" + code + "m" + text + "\033[0m"
}

func info(format string, a ...any) { fmt.Printf(format+"\n", a...) }
func ok(format string, a ...any)   { fmt.Println(c("0;32", "✓ ") + fmt.Sprintf(format, a...)) }

func warn(format string, a ...any) {
	os.Stdout.Sync() // 否则管道里 stderr 会插到前面, 行序乱掉
	fmt.Fprintln(os.Stderr, c("0;33", "! ")+fmt.Sprintf(format, a...))
}

func fail(format string, a ...any) {
	os.Stdout.Sync()
	fmt.Fprintln(os.Stderr, c("0;31", "✗ ")+fmt.Sprintf(format, a...))
}

// ---------------------------------------------------------------------------
// 检查
// ---------------------------------------------------------------------------

// repoRoot 从 cwd 向上找 go.mod 所在目录。按标记文件定位而不是 cwd。
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	start := dir
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("从 %s 向上找不到 go.mod, 请在仓库内执行", start)
		}
		dir = parent
	}
}

func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkLinuxELF 返回空串表示是 x86-64 的 Linux ELF, 否则返回一句人读的原因。
func checkLinuxELF(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Sprintf("打不开: %v", err)
	}
	defer f.Close()

	head := make([]byte, 20)
	if n, err := io.ReadFull(f, head); err != nil || n < 20 {
		return "文件太小, 不像可执行文件"
	}
	if string(head[:4]) != string(elfMagic) {
		hint := ""
		if head[0] == 'M' && head[1] == 'Z' {
			hint = " (像是 Windows 的 PE)"
		}
		return "不是 ELF" + hint
	}
	if head[4] != 2 {
		return "不是 64 位 ELF"
	}
	// e_machine 是 16 位, 字节序由 EI_DATA (head[5]) 决定。
	var machine uint16
	if head[5] == 1 {
		machine = uint16(head[18]) | uint16(head[19])<<8
	} else {
		machine = uint16(head[19]) | uint16(head[18])<<8
	}
	if machine != 62 { // EM_X86_64
		return fmt.Sprintf("不是 x86-64 (e_machine=%d)", machine)
	}
	return ""
}

// binaryVersion 跑一下 `<binary> --wrapper-version` (不是 --version: 别的 flag 都要原样
// 转交给真 ssh); 跑不起来返回空串 (不致命, 只是少一行信息)。
func binaryVersion(path string) string {
	out, err := exec.Command(path, "--wrapper-version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// newestSourceMTime 是仓库里最新的 .go 文件的 mtime, 用来发现"忘了重新构建就部署"。
func newestSourceMTime(root string) time.Time {
	var newest time.Time
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // 单个目录读不了不该让整次部署失败
		}
		if d.IsDir() {
			if path != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || skipFiles[d.Name()] {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		return nil
	})
	return newest
}

// ---------------------------------------------------------------------------
// 部署
// ---------------------------------------------------------------------------

// deployFile 把 src 部署到 dst, 返回 (是否成功, 一句人读的结果)。
//
// 内容相同直接跳过。写入走"临时文件 + 原子改名": 目标可能正在被执行, 直接写会 ETXTBSY
// 或让并发的读方拿到半个文件。
func deployFile(src, dst string, executable, dryRun bool) (bool, string) {
	verb := "新建"
	if fi, err := os.Stat(dst); err == nil {
		if !fi.Mode().IsRegular() {
			return false, "目标已存在且不是普通文件"
		}
		srcSum, err1 := fileMD5(src)
		dstSum, err2 := fileMD5(dst)
		if err1 != nil || err2 != nil {
			return false, fmt.Sprintf("读取失败: %v%v", err1, err2)
		}
		if srcSum == dstSum {
			return true, "跳过 (内容相同)"
		}
		verb = "覆盖"
	}

	if dryRun {
		return true, verb + " (预演, 未写盘)"
	}

	// 临时文件必须与目标同目录: 原子改名只在同一文件系统内成立。
	tmp := filepath.Join(filepath.Dir(dst), fmt.Sprintf(".%s.deploy.%d.tmp", filepath.Base(dst), os.Getpid()))
	if err := copyFile(src, tmp, executable); err != nil {
		os.Remove(tmp)
		return false, err.Error()
	}
	if err := os.Rename(tmp, dst); err != nil { // 原子: 老 inode 上正在跑的进程不受影响
		os.Remove(tmp)
		return false, err.Error()
	}
	return true, verb
}

func copyFile(src, dst string, executable bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	mode := os.FileMode(0o644)
	if executable {
		mode = 0o755
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	// 保住源文件的 mtime: "这个二进制是哪次构建的"要能回答。
	if fi, err := os.Stat(src); err == nil {
		os.Chtimes(dst, time.Now(), fi.ModTime())
	}
	return os.Chmod(dst, mode)
}

// resolveTargets 展开并检查目标目录。dryRun 下 -mkdir 只是"算它存在", 不真建 ——
// 说了不写盘就一个字节都不写, 包括目录。
func resolveTargets(raw []string, mkdir, dryRun bool) ([]string, []string) {
	var targets, problems []string
	for _, t := range raw {
		p, err := expandPath(t)
		if err != nil {
			problems = append(problems, fmt.Sprintf("解析 %s 失败: %v", t, err))
			continue
		}
		fi, err := os.Stat(p)
		switch {
		case err == nil && fi.IsDir():
			targets = append(targets, p)
		case err == nil:
			problems = append(problems, fmt.Sprintf("%s 存在但不是目录", p))
		case mkdir && dryRun:
			targets = append(targets, p)
		case mkdir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				problems = append(problems, fmt.Sprintf("创建 %s 失败: %v", p, err))
			} else {
				targets = append(targets, p)
			}
		default:
			problems = append(problems, fmt.Sprintf("%s 不存在 (要新建目标目录加 -mkdir)", p))
		}
	}
	return targets, problems
}

// expandPath 展开 `~` 并取绝对路径。Go 不像 shell 会自动展开 `~`。
func expandPath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
	}
	return filepath.Abs(p)
}

// stringList 是可重复给的 flag.Value。
type stringList []string

func (l *stringList) String() string { return "" }

func (l *stringList) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("值不能是空串")
	}
	*l = append(*l, strings.TrimSpace(v))
	return nil
}

// ---------------------------------------------------------------------------

func main() {
	var targets, only stringList
	flag.Var(&targets, "t", "部署目标目录 (可重复; 给了就完全取代默认的两个)")
	flag.Var(&only, "only", "只部署指定的二进制 (可重复; 默认两个都装)")
	dryRun := flag.Bool("n", false, "只打印要做什么, 不写盘")
	mkdir := flag.Bool("mkdir", false, "目标目录不存在时创建它")
	skipELF := flag.Bool("skip-elf-check", false, "跳过 Linux x86-64 ELF 检查 (交叉部署到别的架构时用)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "把 build/{%s} 部署到本机运行位置 (不碰配置文件)\n", strings.Join(binaries, ","))
		fmt.Fprint(os.Stderr, "\n用法: go run deploy.go [flags]\n\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\n默认目标: %s\n构建产物由 go run build.go 生成 (交叉编译: go run build.go -t linux/amd64)。\n",
			strings.Join(defaultTargets, "  "))
	}
	flag.Parse()

	os.Exit(realMain(targets, only, *dryRun, *mkdir, *skipELF))
}

func realMain(targets, only stringList, dryRun, mkdir, skipELF bool) int {
	root, err := repoRoot()
	if err != nil {
		fail("%v", err)
		return 1
	}

	// --- 挑要装哪几个 ---
	wanted := binaries
	if len(only) > 0 {
		for _, name := range only {
			found := false
			for _, b := range binaries {
				if b == name {
					found = true
					break
				}
			}
			if !found {
				fail("-only %q 不是本仓库的产物; 可选: %s", name, strings.Join(binaries, " "))
				return 2
			}
		}
		wanted = only
	}

	// --- 源文件 ---
	var plan []string
	for _, name := range wanted {
		src := filepath.Join(root, "build", name)
		if fi, err := os.Stat(src); err != nil || !fi.Mode().IsRegular() {
			fail("构建产物不存在: %s", src)
			info("  先跑 go run build.go 生成它。")
			return 1
		}
		if !skipELF {
			if why := checkLinuxELF(src); why != "" {
				fail("%s %s", src, why)
				info("  /data/cmbin 会被 `chmdply push --task cmbin` 分发到十几台 docker,")
				info("  装错平台不会在这里报错, 而是跟着扩散出去。")
				info("  交叉编译 linux 版: go run build.go -t linux/amd64")
				return 1
			}
		}
		plan = append(plan, src)
	}

	// --- 目标目录 ---
	raw := []string(targets)
	if len(raw) == 0 {
		raw = defaultTargets
	}
	resolved, problems := resolveTargets(raw, mkdir, dryRun)
	for _, p := range problems {
		fail("%s", p)
	}
	if len(resolved) == 0 {
		return 1
	}

	// --- 概览 ---
	info("仓库: %s", root)
	fi, _ := os.Stat(plan[0])
	ver := binaryVersion(plan[0])
	if ver == "" {
		ver = "版本未知"
	}
	info("产物: build/{%s}  (%s, 构建于 %s)", strings.Join(wanted, ","), c("1;36", ver),
		fi.ModTime().Format("2006-01-02 15:04"))
	if newest := newestSourceMTime(root); newest.After(fi.ModTime()) {
		warn("有 .go 文件比产物新 —— 可能忘了重新构建 (go run build.go)")
	}
	info("配置: 不部署 (ssh-wrapper-config.toml 由人手维护在目标目录或 $SSH_WRAPPER_CONFIG)")
	if dryRun {
		info("%s", c("0;33", "预演模式: 不会写盘"))
	}
	info("")

	// --- 执行 ---
	failed := 0
	for _, target := range resolved {
		info("%s", c("1;36", target))
		for _, src := range plan {
			name := filepath.Base(src)
			success, detail := deployFile(src, filepath.Join(target, name), true, dryRun)
			line := fmt.Sprintf("%-24s %s", name, detail)
			if success {
				ok("%s", line)
			} else {
				fail("%s", line)
				failed++
			}
		}
		info("")
	}

	if failed > 0 {
		fail("%d 项失败", failed)
		return 1
	}
	ok("部署完成: %d 个目标 × %d 个文件", len(resolved), len(plan))
	return 0
}
