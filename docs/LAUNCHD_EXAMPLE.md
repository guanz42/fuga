# 可选：macOS `launchd` 前台托管 `fuga serve` 示例

`fuga serve` 按设计为**按需前台进程**（非内置常驻守护进程，见 [PRD_v0.2.md](PRD_v0.2.md) §2）。若个人开发者希望在 macOS 登录会话内自动拉起并随退出优雅停机，可按需使用以下用户级 `LaunchAgent` 模板。

## 1. 准备 Token 文件（仅非回环监听时需要）

若仅监听 `127.0.0.1:7788`（默认），无需 Token 文件；若需通过 Tailscale/局域网暴露非回环地址，先创建 `0600` 权限的随机 Token 文件（至少 16 字节）：

```bash
mkdir -p ~/.fuga
openssl rand -hex 24 > ~/.fuga/serve.token
chmod 600 ~/.fuga/serve.token
```

## 2. 放置用户级 plist

将以下内容保存为 `~/Library/LaunchAgents/local.fuga.serve.plist`（替换 `<USER>` 与 `fuga` 二进制路径）：

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>local.fuga.serve</string>

  <key>ProgramArguments</key>
  <array>
    <string>/Users/&lt;USER&gt;/bin/fuga</string>
    <string>serve</string>
    <string>--listen</string>
    <string>127.0.0.1:7788</string>
  </array>

  <key>EnvironmentVariables</key>
  <dict>
    <!-- 可选：通过环境变量注入飞书凭据，避免明文写入 ~/.fuga/config.json -->
    <!-- <key>FUGA_FEISHU_APP_ID</key><string>cli_xxx</string> -->
    <!-- <key>FUGA_FEISHU_APP_SECRET</key><string>xxx</string> -->
    <!-- <key>FUGA_FEISHU_NOTIFY_CHAT_ID</key><string>oc_xxx</string> -->
    <key>PATH</key>
    <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>
  </dict>

  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <false/>
  <!-- 留足时间让 fuga serve 响应 SIGTERM 并等待活跃 resume 子进程组确认退出 -->
  <key>ExitTimeOut</key>
  <integer>35</integer>

  <key>StandardOutPath</key>
  <string>/Users/&lt;USER&gt;/.fuga/serve.stdout.log</string>
  <key>StandardErrorPath</key>
  <string>/Users/&lt;USER&gt;/.fuga/serve.stderr.log</string>
</dict>
</plist>
```

## 3. 加载与停止

```bash
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/local.fuga.serve.plist
launchctl kickstart -k gui/$(id -u)/local.fuga.serve
# 优雅停止（发送 SIGTERM，fuga serve 会先清理活跃 resume 子进程组再退出）
launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/local.fuga.serve.plist
```
