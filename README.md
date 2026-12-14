# ssh-wrapper / scp-wrapper

<p align="center">
  <img src="docs/assets/you-shall-pass.png" alt="You shall pass" width="512">
</p>

两个程序按 Host 别名从 TOML 选择密码，调用系统 OpenSSH 执行登录或文件传输。
`ssh-wrapper` 也可供 VS Code Remote-SSH 使用。未配置的别名仍可沿用
`~/.ssh/config` 和密钥登录。

## 快速开始

准备 Go 1.23 或更高版本和系统 OpenSSH 客户端，在仓库根目录运行
`go run build.go`。默认输出目录是 `build/`。首次构建会复制
[配置模板](ssh-wrapper-config.toml)，已有配置会保留。

编辑 **输出目录** 里的 `ssh-wrapper-config.toml`。下文统一使用以下独立示例，
别名与仓库模板不同。实际连接前请换成自己的连接信息。

```toml
[wrapper]
force_password_auth = true

[servers]
"example-a" = { host = "192.0.2.10", port = 2200, user = "app", password = "change-me" }
```

**密码以明文保存。** 请只在已忽略的 `build/` 或仓库外维护真实配置，避免放入共享
目录。建议 Unix 文件权限设为 `0600`，Windows 用 ACL 限制访问。不要提交真实连接信息。

将产物目录加入 `PATH`，或直接使用可执行文件路径。以下命令以 Linux amd64 为例，
Windows amd64 对应 `ssh-wrapper.exe` 和 `scp-wrapper.exe`。其他平台的文件名见下表。

```sh
ssh-wrapper --wrapper-list         # 核对别名、用户、地址和端口
ssh-wrapper -G example-a           # 查看 OpenSSH 生效配置，无需登录
ssh-wrapper example-a
ssh-wrapper example-a echo hello
ssh-wrapper -L 6801:localhost:28001 example-a
scp-wrapper local.zip example-a:/tmp/
scp-wrapper example-a:/tmp/result.zip .
scp-wrapper scp://app@example-a:2200/tmp/result.zip .
```

首次连接时请先核对主机指纹。askpass 对包含 `yes/no` 或 `confirm host key`
的提示回答 `no`，对其他提示返回该别名的密码。它无法区分密码、私钥口令和一次性验证码。

## 配置与参数优先级

默认读取可执行文件旁的 `ssh-wrapper-config.toml`。可通过 `SSH_WRAPPER_CONFIG`
指定其他路径，两个程序可以共用同一文件。

| 字段 | 规则 |
| --- | --- |
| `servers."别名"` | 按字面匹配，区分大小写，禁止空白和 `* ? !` |
| `host` | 必填，也接受 `hostname`，两者都有值时必须一致 |
| `port`、`user` | 必填，端口为 1–65535，用户名非空且无空白 |
| `password` | 必须显式填写，允许空字符串 |
| `options` | 可选，字符串键值按 `-o Name=Value` 传入，也会写入生成的 Host 配置 |
| `wrapper.real_ssh`、`wrapper.real_scp` | 可选，指定客户端路径，相对路径从 TOML 所在目录解析 |
| `wrapper.force_password_auth` | 默认开启，优先使用密码和键盘交互认证，禁用公钥认证，限制密码提示为一次 |

需要额外选项时，可以在上例末尾追加一个展开的服务器表。不要在 `options`
中放秘密信息。程序拒绝其中的 `Password`、`HostName`、`Port` 和 `User`。

```toml
[servers."example-b"]
host = "192.0.2.20"
port = 22
user = "app"
password = "change-me"

[servers."example-b".options]
ConnectTimeout = "10"
```

- **无远端目标**时直接查找系统客户端，跳过 TOML，包括 `ssh-wrapper -V`。
- **有远端目标**时，文件不存在则透传。文件存在时会校验全部条目，配置错误会中止执行。
  未命中别名时保留原参数和环境，仍使用配置指定的客户端。
- **命中别名**时，程序在显式选项之后、目标或 `--` 之前插入默认值，保留远程命令。
  OpenSSH 通过 `SSH_ASKPASS` 回调同一程序。设置 `force_password_auth = false`
  只取消额外的认证选项，仍会启用 askpass。
- **SCP** 保留路径中显式指定的用户和 URI 端口。可传多个本地文件或同一远端的多个路径。
  涉及不同远端别名且至少一个命中 TOML 时，程序拒绝执行。全部未命中时交给系统 SCP。

## VS Code Remote-SSH

将 `settings.json` 的 `remote.SSH.path` 设为本机 wrapper 的绝对路径。例如在 Windows 上使用

```json
{
  "remote.SSH.path": "C:\\tools\\ssh-wrapper\\ssh-wrapper.exe"
}
```

Remote-SSH 从 OpenSSH 配置枚举 Host。可以手动维护同名别名，也可以先运行
`ssh-wrapper --wrapper-print-config` 预览，再运行 `ssh-wrapper --wrapper-install`。

安装会在 TOML 旁重写 `ssh-wrapper.hosts.conf`，按别名排序，省略密码字段。
如果用户的 `~/.ssh/config` 中没有相同的 `Include` 行，程序会将其插入文件顶部，
保留原内容。修改 TOML 后重新安装即可刷新。移动配置文件后需自行清理旧的 `Include`。

## 构建与部署

```sh
go run build.go -vet -test                 # 构建前运行静态检查和测试
go run build.go -t linux/amd64 -t windows/amd64
go run build.go -all                       # Linux、macOS、Windows 各 amd64 和 arm64
go run build.go -n                         # 预演
```

默认先运行 `go fmt ./...`，可用 `-no-fmt` 跳过。`-o` 指定输出目录，
`-no-config` 跳过模板复制。下表以 SSH 为例，SCP 将文件名前缀换成 `scp-wrapper`。

| 目标 | 文件名 |
| --- | --- |
| Linux amd64 | `ssh-wrapper` |
| Windows amd64 | `ssh-wrapper.exe` |
| 其他 | `ssh-wrapper-<goos>-<goarch>`，Windows 另加 `.exe` |

`deploy.go` 默认检查 `build/ssh-wrapper` 和 `build/scp-wrapper` 是否为 Linux
x86-64 ELF。它只安装二进制，跳过内容相同的文件，通过临时文件和原子改名更新。
请单独维护配置或设置 `SSH_WRAPPER_CONFIG`。

```sh
go run deploy.go -n                        # 预演
go run deploy.go                           # 默认目标为 /data/cmbin 和 ~/bin
go run deploy.go -t ~/bin -mkdir           # 指定目标替代默认目录，可重复指定 -t
go run deploy.go -only ssh-wrapper         # 只安装 SSH wrapper
```

使用 `ssh-wrapper --wrapper-help` 查看命令，`--wrapper-version` 查看版本。
开发约束见 [AGENTS.md](AGENTS.md)，早期参数解析问题见
[0.2.0 审阅记录](docs/history/implementation-review.md)。
