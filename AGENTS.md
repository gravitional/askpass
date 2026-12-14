# AGENTS.md

## 入口与分工

用户操作见 [README.md](README.md)。运行逻辑在 `main.go`，测试在 `main_test.go`。
程序调用系统 OpenSSH，不实现 SSH 协议，也不使用 PTY 或监听终端提示。

- `run` 通过 `invocationClient` 从可执行文件名选择客户端。去掉扩展名后，
  名称含 `scp`（忽略大小写）走 SCP，其余走 SSH。
- `runClient` 依次处理 askpass 回调、首参数为 `--wrapper-*` 的管理命令和常规调用。
- `runAskpass` 重新读取配置，按别名选择密码。提示含 `yes/no` 或
  `confirm host key` 时回答 `no`，其他提示返回密码。

## 构建与部署

只维护 `build.go` 和 `deploy.go` 两个入口。保留 `//go:build ignore`，
脚本只用标准库，不新增并行脚本或恢复 `backup/` 中的旧脚本。

```sh
go run build.go                    # 本机平台，默认先执行 go fmt ./...
go run build.go -all -n            # 预演六个发布目标
go run deploy.go -n                # 预演部署到 /data/cmbin 和 ~/bin
```

- 两个产物从同一个 Go 包构建。仅 Linux amd64 使用裸名，Windows amd64 加
  `.exe`，其余目标加 `-<goos>-<goarch>`，Windows 还需加 `.exe`。
- 输出目录默认是 `build/`。除非指定 `-no-config`，仅在配置不存在时复制示例，
  创建权限为 `0600`。不得覆盖已有配置。
- `deploy.go` 按裸名读取 `build/` 中的产物，默认验证 Linux x86-64 ELF。
  保留内容相同则跳过、临时文件写入和原子替换行为。绝不部署配置。

## 参数与环境

- `sshDestinationIndex` 负责寻找 OpenSSH 目标参数。修改参数解析时必须覆盖
  `-V`、`-G`、带参数短选项、组合短选项、`--` 和远程命令。
- `configuredSSHArgs` 必须把 TOML 默认值插在目标 Host 之前，并保留用户显式
  SSH 选项的更高优先级。目标 Host 后面的参数属于远程命令，不能重排。
- `scpRemoteAliases` 必须识别 `host:path`、`user@host:path`、`scp://` URI 和
  Windows 盘符路径，按别名去重。
  多个不同远端中只要有一个命中配置就拒绝，全部未命中则透传。
- `executeClient` 必须透传 stdin/stdout/stderr 和 OpenSSH 退出码。
- `SSH_ASKPASS_REQUIRE=force`、`SSH_ASKPASS`、`DISPLAY` 以及
  `_SSH_WRAPPER_ASKPASS`、`_SSH_WRAPPER_ALIAS` 和 `SSH_WRAPPER_CONFIG`
  是 askpass 调用链的一部分，修改时必须同时验证 wrapper 与 askpass 分支。
- 无远端目标（如单独的 `-V`）不读取 TOML。有目标但文件不存在时也直接调用系统客户端。
  文件存在时先校验全部服务器，再匹配别名。未命中时保留原参数和环境，
  仍使用配置指定的客户端。需要读取配置的管理命令不能套用缺文件透传逻辑。

## 配置规则

- 正式配置名为 `ssh-wrapper-config.toml`，默认和可执行文件同目录。
- `SSH_WRAPPER_CONFIG` 只用于覆盖配置路径，适合开发和测试。
- 项目中的 `ssh-wrapper-config.toml` 是可提交示例，只能使用假密码 `change-me`。
  不要在仓库文件、测试或文档中写真实密码。
- 本项目源码公开，严禁向代码仓库（包括源码、测试、文档、示例配置、日志和 Git
  历史）提交真实服务器 IP、Host、用户名、密码或其他内部连接信息。示例地址只能
  使用 RFC 5737 保留网段（如 `192.0.2.0/24`）、`example.*` 域名和明显的占位密码
  （如 `change-me`）。提交前必须检查暂存内容。一旦误提交，删除当前文件并不足以
  清除 Git 历史，必须立即按凭据泄露处理。
- 部署时应在 `build/` 或其他分发目录修改配置。`build/` 已被 `.gitignore` 忽略。
- Host 别名必须是 OpenSSH 可直接使用的字面名称，不支持 `*`、`?` 等模式。
- `Password` 不能通过 `options` 进入 OpenSSH config。生成配置必须始终不含密码。
- `host` 和 `hostname` 是兼容字段，新文档和示例优先使用 `host`。
- TOML 同时支持 `[servers]` 下的内联服务器表和 `[servers."alias"]` 展开子表，
  常规示例优先用前者，需要 `options` 或详细注释时可用后者。

## VS Code 与 OpenSSH config

VS Code Remote-SSH 从 `~/.ssh/config` 枚举 Host。`--wrapper-install` 会：

1. 在 TOML 旁写入 `ssh-wrapper.hosts.conf`。
2. 在用户 SSH config 顶部加入一条 `Include`。

安装逻辑必须满足：

- 不覆盖或删除用户原有 SSH config 内容。
- 重复执行是幂等的，不重复写入 `Include`。
- 生成文件不包含密码。
- Host 按别名排序，以保持输出稳定。

仅在临时 `HOME` / `USERPROFILE` 和临时 TOML 目录下验证安装。
同一路径重复安装应刷新生成文件，切换路径不会清理之前的 Include。

## 测试要求

行为修改至少覆盖对应单元测试。高风险路径包括：

- TOML 缺失、语法错误、字段冲突和非法端口。
- 不同 Host 对应不同密码。
- 主机密钥确认提示不得被误当成密码提示。
- SSH 参数中的目标识别和命令行优先级。
- SCP 上传、下载、URI、Windows 路径、选项参数和多远端拒绝。
- 环境变量替换在 Windows 上大小写不敏感。
- OpenSSH config 生成不泄露密码。
- `--wrapper-install` 保留原配置且重复执行结果一致。

完成修改后至少运行以下检查。只在本机平台执行测试，不直接运行交叉编译的测试程序。

```sh
go test ./...
go vet ./...
go run build.go -no-fmt -no-config -t linux/amd64 -t windows/amd64
```

## 安全边界

明文密码是本项目明确接受的业务要求，不要擅自改为交互输入、系统凭据库或加密
格式，从而破坏无人值守登录。可以增加可选的安全后端，但必须保留现有 TOML 行为
和兼容性。

日志、错误、测试失败信息、生成的 OpenSSH config 和管理命令输出都不得打印
密码。不要运行会真实连接公司服务器或修改用户 SSH 配置的测试，除非用户明确
要求。
