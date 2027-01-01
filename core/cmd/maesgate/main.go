// Command maesgate 是 MaesGate 中心服务端与运维二进制的唯一入口。
// 所有架构师/执行器任务操作统一收口到 maesgate-agent（CLI 与 MCP 同源），本二进制不再保留单机客户端命令。
package main

import (
	"fmt"
	"os"

	"github.com/744855705/maesgate/core/internal/daemon"
)

// usage 是唯一的帮助文本（错误路径也打印它，避免两种口径漂移）。
const usage = `maesgate — MaesGate 中心服务端与运维控制面

用法: maesgate <command> [args]
（任务组/任务/Helper/监听/MCP 等客户端操作请改用 maesgate-agent）

服务运维:
  serve [--listen 0.0.0.0:7420] 前台启动 HTTP/SSE 服务（默认 0.0.0.0:7420）
  install [--dir <dir>]           原生安装服务端二进制（默认 ~/.local/bin，幂等不降级）
  uninstall [--dir <dir>]         原生卸载服务端二进制（保留 ~/.maesgate 数据与令牌）
  version                         输出服务端版本号
  auth init [--key <key>] [--force]
                                  初始化/重置本机 Admin Key（明文只输出一次）
  auth session list|revoke <session-id>
                                  查看活跃管理员会话 / 吊销指定会话
  auth node list [--status <s>] [--role <r>] [--online <true|false>] [--q <text>]
  auth node approve <node-id> [--ttl <sec>]
  auth node pairing-code <node-id> [--role <r>] [--ttl <sec>]
  auth node rotate <node-id> [--ttl <sec>]
  auth node revoke <node-id>      节点授权 / 配对码 / 轮换 / 吊销
  git hook pre-receive            服务端 Go pre-receive Hook（Managed Git 裸仓直接调用）
  up                              确保守护进程在跑（必要时独立拉起）
  down                            按 daemon.json 的 PID 停止守护进程
  status                          输出守护进程与健康检查状态
  ui [--open]                     确保守护进程在跑并打印看板 URL
  recover                         容灾对账与离线暂存补交
  notify-test                     发送一条纯单向测试推送

运维与可用性 (v0.1.1):
  doctor                                一键体检（版本/守护可达与漂移/Admin Key/数据库/git/Managed Git/执行器/配置）
  restart                               平滑重启守护进程（切换新版本二进制）
  logs [-n 200] [--local]               查看守护进程日志（默认走控制面，不可达或 --local 直读本地）
  prune [--older-than 30d] [--dry-run]  清理过期事件（支持 30d / 720h）
  backup [--out <path>]                 在线热备份 maesgate.db（--out 省略写默认 backups/ 目录）
  config [show | set <key> <value>]     查看或修改统一配置（在线热更新，离线直接写盘）

已下线（请改用 maesgate-agent）:
  create-group / list-groups / group-info / group-notes / delete-group / start-group /
  add-task / dispatch / task-info / claim / submit-plan / approve-plan / reject-plan /
  start-execution / progress / submit-verify / request-rework / approve-delivery /
  resolve-escalation / hold / release / cancel / send / report / issue / ask / questions /
  answer / nudge / interrupt / intervene / reset-session / session-state /
  list-executors / register-executor / pending-actions / helper / watch / watch-group / mcp

环境变量: MAESGATE_HOME (默认 ~/.maesgate) / MAESGATE_ADDR (默认 0.0.0.0:7420) /
          MAESGATE_URL (默认 http://<ADDR>) / MAESGATE_NO_AUTOSTART=1 禁止自动拉起 /
          MAESGATE_ARCHITECT_ID 架构师身份（可被任意子命令的 --architect 覆盖）
全局选项: --format json|pretty|table（默认 json；table 对列表类输出对齐 ASCII 表格）
`

// main 只做分发：每个子命令自己负责参数解析与 JSON 输出。
func main() {
	os.Exit(run(os.Args[1:]))
}

// legacyClientCommands 是已彻底下线的旧单机客户端命令；命中时返回迁移到 maesgate-agent 的清晰错误。
var legacyClientCommands = map[string]struct{}{
	"create-group": {}, "list-groups": {}, "group-info": {}, "group-notes": {}, "delete-group": {},
	"start-group": {}, "add-task": {}, "dispatch": {}, "task-info": {}, "claim": {},
	"submit-plan": {}, "approve-plan": {}, "reject-plan": {}, "start-execution": {}, "progress": {},
	"submit-verify": {}, "request-rework": {}, "approve-delivery": {}, "resolve-escalation": {},
	"hold": {}, "release": {}, "cancel": {}, "send": {}, "report": {}, "issue": {}, "ask": {},
	"questions": {}, "answer": {}, "nudge": {}, "interrupt": {}, "intervene": {},
	"reset-session": {}, "session-state": {}, "list-executors": {}, "register-executor": {},
	"pending-actions": {}, "helper": {}, "watch": {}, "watch-group": {}, "mcp": {},
}

// run 是 main 的可测试内核。
func run(args []string) int {
	architectOverride = ""
	formatOverride = ""
	defer func() {
		architectOverride = ""
		formatOverride = ""
	}()
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return exitUsage
	}
	cleaned, architect, extractErr := extractArchitectFlag(args)
	if extractErr != nil {
		return fail(extractErr)
	}
	cleaned, format, formatErr := extractFormatFlag(cleaned)
	if formatErr != nil {
		return fail(formatErr)
	}
	architectOverride = architect
	formatOverride = format
	args = cleaned
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return exitUsage
	}
	command := args[0]
	rest := args[1:]
	switch command {
	case "serve":
		return cmdServe(rest)
	case "install":
		return cmdInstall(rest)
	case "uninstall":
		return cmdUninstall(rest)
	case "auth":
		return cmdAuth(rest)
	case "git":
		return cmdGit(rest)
	case "up":
		return cmdUp(rest)
	case "down":
		return cmdDown(rest)
	case "status":
		return cmdStatus(rest)
	case "ui":
		return cmdUI(rest)
	case "recover":
		return cmdRecover(rest)
	case "notify-test":
		return cmdNotifyTest(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "restart":
		return cmdRestart(rest)
	case "logs":
		return cmdLogs(rest)
	case "prune":
		return cmdPrune(rest)
	case "backup":
		return cmdBackup(rest)
	case "config":
		return cmdConfig(rest)
	case "version", "--version", "-v":
		return printJSON(map[string]any{"ok": true, "version": daemon.Version})
	case "help", "--help", "-h":
		fmt.Fprint(os.Stdout, usage)
		return exitOK
	}
	if _, legacy := legacyClientCommands[command]; legacy {
		return fail(fmt.Errorf("command %q 已从 maesgate 下线：maesgate 仅保留中心服务端与运维命令，任务/Helper/监听/MCP 等客户端操作请改用 maesgate-agent（maesgate-agent --help）", command))
	}
	fmt.Fprintf(os.Stderr, "maesgate: unknown command %q\n%s", command, usage)
	return exitUsage
}
