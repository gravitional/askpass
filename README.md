# ssh-wrapper / scp-wrapper

<p align="center">
  <img src="docs/assets/you-shall-pass.png" alt="You shall pass" width="512">
</p>

两个程序按 Host 别名从 TOML 选择密码，调用系统 OpenSSH 执行登录或文件传输。
`ssh-wrapper` 也可供 VS Code Remote-SSH 使用。未配置的别名仍可沿用
`~/.ssh/config` 和密钥登录。

## 构建

需要 Go 1.23 或更高版本。运行时需要系统 OpenSSH 客户端。

```sh
go run build.go                   # 构建本机版本
go run build.go -t linux/amd64    # 指定目标平台
```

两个程序默认输出到 `build/`。首次构建会复制[配置模板](ssh-wrapper-config.toml)，
已有配置不会被覆盖。其他平台的文件名和安装方式见[构建与部署](docs/usage.md#构建与部署)。

## 快速入门

编辑 `build/ssh-wrapper-config.toml`，将示例地址、用户名和密码换成自己的连接信息。
**密码以明文保存，请限制文件访问权限，勿提交真实配置。**

```toml
[servers]
"example-a" = { host = "192.0.2.10", port = 2200, user = "app", password = "change-me" }
```

在 Linux amd64 上，从仓库根目录运行以下命令。Windows amd64 请在程序名后加 `.exe`。

```sh
./build/ssh-wrapper --wrapper-list             # 检查别名
./build/ssh-wrapper example-a                  # 登录
./build/scp-wrapper local.zip example-a:/tmp/  # 上传文件
```

首次连接请先核对主机指纹，程序不会自动确认未知主机密钥。
更多示例见[使用指南](docs/usage.md)和 [VS Code Remote-SSH 设置](docs/usage.md#vs-code-remote-ssh)。
