//go:build ignore

// build.go — 构建 ssh-wrapper / scp-wrapper: 本机构建与交叉编译, Linux / Windows / macOS
// 同一个脚本。
//
// 用法 (不需要先编译它):
//
//	go run build.go                    # 本机平台 → build/
//	go run build.go -t linux/amd64     # 交叉编译 (deploy.go 要的那份)
//	go run build.go -all               # .gitlab-ci.yml 里那六个发布目标
//	go run build.go -vet -test         # 构建前过 go vet / go test
//	go run build.go -n                 # 预演
//
// 一份源码出两个二进制: 程序按 argv[0] 判断自己是 ssh 还是 scp 的包装 (clientSSH /
// clientSCP), 所以两个产物内容相同、只有文件名不同。别把它改成只出一个再做符号链接 ——
// 产物要 scp 到各种机器上, 符号链接过不去。
//
// `//go:build ignore` 让它不被 `go build ./...` / `go vet ./...` 收进任何包 (仓库根是
// `package main`, 否则这里的 main 会和 main.go 撞), 只在被显式 `go run build.go` 时才
// 编译。只用标准库, 不新增依赖。
//
// 与 chmdply / synctools 仓库的 build.go 同一形状 (便于对着 diff), 但没有共享代码。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

// binaries 是本仓库要产出的可执行文件名; 都由仓库根这一个 main 包编出来。
var binaries = []string{"ssh-wrapper", "scp-wrapper"}

// exampleConfig 在 build/ 下播种一份可编辑的配置: 真实服务器地址与密码只写在 build/
// (已被 .gitignore 忽略), 仓库里那份是脱敏样例。**已存在就不动** —— 覆盖掉的是用户
// 手写的凭据, 而且不会有任何报错。
const exampleConfig = "ssh-wrapper-config.toml"

// 目标平台。
type target struct{ os, arch string }

func (t target) String() string { return t.os + "/" + t.arch }

// allTargets 与 .gitlab-ci.yml 的 package_* job 一一对应。
var allTargets = []target{
	{"linux", "amd64"},
	{"linux", "arm64"},
	{"darwin", "amd64"},
	{"darwin", "arm64"},
	{"windows", "amd64"},
	{"windows", "arm64"},
}

// canonicalName 里的目标可以占用无平台后缀的名字。
//
// 理由: `deploy.go` 按字面读 `build/ssh-wrapper` 与 `build/scp-wrapper`。被 darwin 产物
// 盖掉的话部署时不报错, 而是等到在目标机上跑起来才炸成 "cannot execute binary file"。
var canonicalName = map[target]bool{
	{"linux", "amd64"}:   true,
	{"windows", "amd64"}: true,
}

// ---------------------------------------------------------------------------
// 输出 (与 deploy.go 同一套记号)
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

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 2; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMG"[exp])
}

// ---------------------------------------------------------------------------
// 定位与取信息
// ---------------------------------------------------------------------------

// repoRoot 从 cwd 向上找 go.mod 所在目录。
//
// Go 没有 Python 的 `__file__`: `go run` 起来的程序 cwd 是调用者的 cwd, 不是源码位置。
// 走 runtime.Caller(0) 能拿到编译期路径, 但 -trimpath 下就没了, 靠不住。向上找标记文件
// 才是稳的, 也顺手支持在子目录里执行。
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

// rel 能写成仓库相对路径就写相对的, 否则原样 (-o 可以指到仓库外面)。
func rel(root, path string) string {
	r, err := filepath.Rel(root, path)
	if err != nil || strings.HasPrefix(r, "..") {
		return path
	}
	return r
}

// versionRe 抠 main.go 里的 `version = "ssh-wrapper 0.2.0"`。
// 这里没有 `const` 前缀 —— 它在一个 const 块里, 别把 `const\s+` 写进正则。
var versionRe = regexp.MustCompile(`(?m)^\s*version\s*=\s*"([^"]+)"`)

// sourceVersion 读源码而不是跑产物 —— 交叉编译出来的二进制在本机跑不起来。
func sourceVersion(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "main.go"))
	if err != nil {
		return ""
	}
	if m := versionRe.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

// gitDescribe 返回 `<短 sha>`, 工作区脏时带 `*`; 不是 git 仓库返回空串。
func gitDescribe(root string) string {
	sha, err := output(root, "git", "rev-parse", "--short", "HEAD")
	if err != nil {
		return ""
	}
	if dirty, err := output(root, "git", "status", "--porcelain"); err == nil && dirty != "" {
		return sha + "*"
	}
	return sha
}

func output(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

// hostTarget 问工具链而不是用 runtime.GOOS/GOARCH。
//
// 差别在交叉编译自己的场景: 本脚本被 `go run` 编译时若环境里已经 export 了 GOOS,
// runtime.GOOS 报的是那个被 export 的值, 而不是本机。GOHOSTOS 才一定是本机。
func hostTarget(root string) target {
	out, err := output(root, "go", "env", "GOHOSTOS", "GOHOSTARCH")
	if err == nil {
		if parts := strings.Fields(out); len(parts) == 2 {
			return target{parts[0], parts[1]}
		}
	}
	return target{runtime.GOOS, runtime.GOARCH}
}

// knownTargets 是 `go tool dist list` 给出的合法组合; 拿不到返回 nil。
func knownTargets(root string) map[target]bool {
	out, err := output(root, "go", "tool", "dist", "list")
	if err != nil {
		return nil
	}
	set := map[target]bool{}
	for line := range strings.FieldsSeq(out) {
		if goos, goarch, found := strings.Cut(line, "/"); found {
			set[target{goos, goarch}] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func artifactName(base string, t target) string {
	ext := ""
	if t.os == "windows" {
		ext = ".exe"
	}
	if canonicalName[t] {
		return base + ext
	}
	return fmt.Sprintf("%s-%s-%s%s", base, t.os, t.arch, ext)
}

// ---------------------------------------------------------------------------
// 跑命令
// ---------------------------------------------------------------------------

func showCmd(envPrefix string, args []string) {
	line := strings.Join(args, " ")
	if envPrefix != "" {
		line = envPrefix + " " + line
	}
	fmt.Println("  " + c("0;90", line))
}

// run 把子进程输出直接流到终端。
func run(dir string, env []string, args ...string) error {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// runCapture 收集输出 (go fmt 要看它打印了哪些被改写的文件)。
func runCapture(dir string, args ...string) (string, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.String(), err
}

func buildEnv(t target) []string {
	// CGO_ENABLED=0: 产物要拷到各种机器上当 ssh/scp 的替身跑, 不能指望对面的 glibc。
	return append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS="+t.os,
		"GOARCH="+t.arch,
	)
}

// seedConfig 往 build/ 放一份配置样例; 已存在则原样保留并返回 false。
func seedConfig(root, outDir string, dryRun bool) (bool, error) {
	dst := filepath.Join(outDir, exampleConfig)
	if _, err := os.Stat(dst); err == nil {
		return false, nil
	}
	if dryRun {
		return true, nil
	}
	in, err := os.Open(filepath.Join(root, exampleConfig))
	if err != nil {
		return false, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return false, err
	}
	return true, out.Close()
}

// targetList 是 -t 的 flag.Value: 可以重复给。
type targetList []target

func (l *targetList) String() string { return "" }

func (l *targetList) Set(v string) error {
	text := strings.ReplaceAll(strings.TrimSpace(v), "-", "/")
	goos, goarch, found := strings.Cut(text, "/")
	if !found || goos == "" || goarch == "" {
		return fmt.Errorf("要写成 GOOS/GOARCH, 例如 linux/amd64 (给的是 %q)", v)
	}
	*l = append(*l, target{strings.ToLower(goos), strings.ToLower(goarch)})
	return nil
}

// ---------------------------------------------------------------------------

func main() {
	var targets targetList
	flag.Var(&targets, "t", "构建目标 GOOS/GOARCH (可重复; 给了就取代本机平台)")
	buildAll := flag.Bool("all", false, "构建 .gitlab-ci.yml 里那六个发布目标")
	outDir := flag.String("o", "build", "产物目录")
	dryRun := flag.Bool("n", false, "只打印要跑什么, 不构建")
	noFmt := flag.Bool("no-fmt", false, "不跑 go fmt (默认跑, 与 backup/ 里的老脚本一致)")
	noConfig := flag.Bool("no-config", false, "不往产物目录播种 "+exampleConfig)
	doVet := flag.Bool("vet", false, "构建前跑 go vet ./...")
	doTest := flag.Bool("test", false, "构建前跑 go test ./...")
	debug := flag.Bool("debug", false, "保留符号表 (去掉 -trimpath 与 -ldflags), 给 delve 用")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "构建 %s (本机构建与交叉编译)\n", strings.Join(binaries, " / "))
		fmt.Fprint(os.Stderr, "\n用法: go run build.go [flags]\n\n")
		flag.PrintDefaults()
		fmt.Fprintln(os.Stderr, `
产物命名 (两个二进制各一份, 内容相同, 程序按 argv[0] 区分):
  linux/amd64    → build/ssh-wrapper       (deploy.go 按这个名字读)
  windows/amd64  → build/ssh-wrapper.exe
  其余目标        → build/ssh-wrapper-<goos>-<goarch>[.exe]`)
	}
	flag.Parse()

	os.Exit(realMain(targets, *buildAll, *outDir, *dryRun, *noFmt, *noConfig, *doVet, *doTest, *debug))
}

func realMain(targets targetList, buildAll bool, outDir string, dryRun, noFmt, noConfig, doVet, doTest, debug bool) int {
	root, err := repoRoot()
	if err != nil {
		fail("%v", err)
		return 1
	}

	// --- 目标 ---
	if buildAll && len(targets) > 0 {
		fail("-all 与 -t 同时给了; 要么全量, 要么自己列")
		return 2
	}
	var list []target
	switch {
	case buildAll:
		list = allTargets
	case len(targets) > 0:
		seen := map[target]bool{}
		for _, t := range targets { // 去重且保序
			if !seen[t] {
				seen[t] = true
				list = append(list, t)
			}
		}
		if known := knownTargets(root); known != nil {
			for _, t := range list {
				if !known[t] {
					fail("Go 不认识这个目标: %s", t)
					info("  合法组合看 `go tool dist list`。")
					return 2
				}
			}
		}
	default:
		list = []target{hostTarget(root)}
	}

	out := outDir
	if !filepath.IsAbs(out) {
		out = filepath.Join(root, out)
	}
	if !dryRun {
		if err := os.MkdirAll(out, 0o755); err != nil {
			fail("创建产物目录失败: %v", err)
			return 1
		}
	}

	// --- 构建参数 ---
	// -trimpath: 去掉二进制里的本机绝对路径, 同一次提交在不同机器上出一样的产物。
	// -s -w:     去掉符号表与 DWARF, 产物小一半; 调试时 -debug 关掉。
	var flags []string
	mode := "debug (保留符号表)"
	if !debug {
		flags = []string{"-trimpath", "-ldflags=-s -w"}
		mode = "release (-trimpath -ldflags='-s -w')"
	}

	// --- 概览 ---
	ver, sha := sourceVersion(root), gitDescribe(root)
	verText := c("0;33", "版本未知")
	if ver != "" {
		verText = c("1;36", ver)
	}
	gitText := ""
	if sha != "" {
		gitText = "  git " + sha
	}
	names := make([]string, len(list))
	for i, t := range list {
		names[i] = t.String()
	}
	info("仓库: %s  %s%s", root, verText, gitText)
	info("产物: %s  (%s)", out, strings.Join(binaries, ", "))
	info("模式: %s", mode)
	info("目标: %s", strings.Join(names, "  "))
	if dryRun {
		info("%s", c("0;33", "预演模式: 不会构建"))
	}
	info("")

	// --- go fmt / vet / test ---
	// fmt 只跑一次, 它改的是源码, 与目标平台无关。
	if !noFmt {
		showCmd("", []string{"go", "fmt", "./..."})
		if !dryRun {
			out, err := runCapture(root, "go", "fmt", "./...")
			if err != nil {
				fail("go fmt 失败:")
				fmt.Fprintln(os.Stderr, out)
				return 1
			}
			if changed := strings.Fields(out); len(changed) > 0 {
				sort.Strings(changed)
				warn("go fmt 改写了 %d 个文件: %s", len(changed), strings.Join(changed, "  "))
			}
		}
	}
	for _, step := range []struct {
		enabled bool
		args    []string
	}{
		{doVet, []string{"go", "vet", "./..."}},
		{doTest, []string{"go", "test", "./..."}},
	} {
		if !step.enabled {
			continue
		}
		showCmd("", step.args)
		if dryRun {
			continue
		}
		if err := run(root, os.Environ(), step.args...); err != nil {
			fail("%s 失败, 不继续构建", strings.Join(step.args[:2], " "))
			return 1
		}
		ok("%s 通过", strings.Join(step.args[:2], " "))
	}
	info("")

	// --- 构建 ---
	host := hostTarget(root)
	failed := 0
	for _, t := range list {
		info("%s", c("1;36", "→ "+t.String()))
		for _, base := range binaries {
			dst := filepath.Join(out, artifactName(base, t))
			args := append([]string{"go", "build"}, flags...)
			args = append(args, "-o", dst, ".")
			showCmd(fmt.Sprintf("CGO_ENABLED=0 GOOS=%s GOARCH=%s", t.os, t.arch), args)

			if dryRun {
				ok("预演, 未构建")
				continue
			}

			started := time.Now()
			if err := run(root, buildEnv(t), args...); err != nil {
				fail("go build 失败: %v", err)
				failed++
				continue
			}
			fi, err := os.Stat(dst)
			if err != nil {
				// 构建报成功却没产物, 基本只可能是 -o 指到了目录上。
				fail("构建报成功但产物不存在: %s", dst)
				failed++
				continue
			}
			detail := fmt.Sprintf("%s  %s  %.1fs", rel(root, dst), humanSize(fi.Size()), time.Since(started).Seconds())
			// 本机平台的产物顺手问一下版本: 产物坏掉在这里一次就能发现。
			// 注意是 --wrapper-version 而不是 --version —— 别的 flag 都要原样转交给真 ssh。
			if t == host {
				if hello, err := output(root, dst, "--wrapper-version"); err == nil && hello != "" {
					detail += "  (" + strings.SplitN(hello, "\n", 2)[0] + ")"
				} else {
					warn("产物跑 --wrapper-version 没有输出 —— 产物可能是坏的")
				}
			}
			ok("%s", detail)
		}
		info("")
	}

	if failed > 0 {
		fail("%d 个产物构建失败", failed)
		return 1
	}

	// --- build/ 下的可编辑配置 ---
	if !noConfig {
		created, err := seedConfig(root, out, dryRun)
		switch {
		case err != nil:
			warn("播种 %s 失败: %v", exampleConfig, err)
		case created && dryRun:
			info("将播种 %s (预演, 未写盘)", rel(root, filepath.Join(out, exampleConfig)))
		case created:
			ok("%s  从仓库样例新建 (真实地址/密码只写这份, build/ 不进 git)", rel(root, filepath.Join(out, exampleConfig)))
		default:
			info("%s 已存在, 保留不动", rel(root, filepath.Join(out, exampleConfig)))
		}
	}

	ok("构建完成: %d 个目标 × %d 个二进制", len(list), len(binaries))
	// 只有 linux/amd64 会落到无后缀的名字, 也只有它是 deploy.go 默认要装的那份。
	if !dryRun && slices.Contains(list, target{"linux", "amd64"}) {
		info("装到 /data/cmbin 与 ~/bin: go run deploy.go")
	}
	return 0
}
