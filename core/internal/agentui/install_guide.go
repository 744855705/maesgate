package agentui

import (
	"net/http"
	"strings"
)

type installClientGuide struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	Role           string         `json:"role"`
	SupportedRoles []string       `json:"supported_roles"`
	RoleLabel      string         `json:"role_label"`
	Installed      bool           `json:"installed"`
	Online         bool           `json:"online"`
	PackageName    string         `json:"package_name"`
	Summary        string         `json:"summary"`
	Steps          []string       `json:"steps"`
	Commands       []string       `json:"commands"`
	MCPConfigPath  string         `json:"mcp_config_path"`
	MCPSnippet     map[string]any `json:"mcp_snippet"`
}

func (s *Server) handleInstallGuide(w http.ResponseWriter, r *http.Request) {
	ov, err := s.overview(r.Context(), true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "install_guide_failed", err.Error())
		return
	}
	installedHosts := make(map[string]bool)
	onlineHosts := make(map[string]bool)

	for _, ag := range ov.Agents {
		h := strings.ToLower(strings.TrimSpace(ag.Host))
		if h != "" {
			installedHosts[h] = true
		}
		if ag.Online {
			onlineHosts[h] = true
		}
	}
	for _, client := range ov.OnlineClients {
		h := strings.ToLower(strings.TrimSpace(client.Host))
		if h != "" {
			installedHosts[h] = true
			if client.Online {
				onlineHosts[h] = true
			}
		}
	}

	guides := []installClientGuide{
		{
			ID:             "antigravity",
			Name:           "Antigravity",
			Role:           "architect",
			SupportedRoles: []string{"architect"},
			RoleLabel:      "架构师",
			Installed:      installedHosts["antigravity"],
			Online:         onlineHosts["antigravity"],
			PackageName:    "maesgate-plugin-antigravity-<ver>-<os>-<arch>.tar.gz",
			Summary:        "架构师宿主：负责任务评估、拆包、审批与最终验收；通过通用 MCP 命令接入本机 maesgate-agent 网关。",
			Steps: []string{
				"下载并解压对应平台的 Antigravity 插件包。",
				"在解压目录运行安装命令，自动部署规则/Skill 并写入 ~/.gemini/settings.json（使用通用 --host/--role 参数，不绑定机器随机 ID）。",
				"运行 maesgate-agent up 启动本机网关；在本页顶部绑定 Hub 后，前往 Hub 控制台「节点与授权」一键授权即可上线。",
			},
			Commands: []string{
				"mkdir -p /tmp/maesgate-antigravity && tar -xzf maesgate-plugin-antigravity-*.tar.gz -C /tmp/maesgate-antigravity --strip-components=1",
				"cd /tmp/maesgate-antigravity && ./maesgate-agent install --plugin . --role architect",
				"maesgate-agent up",
			},
			MCPConfigPath: "~/.gemini/settings.json",
			MCPSnippet: map[string]any{
				"mcpServers": map[string]any{
					"maesgate": map[string]any{
						"command": "maesgate-agent",
						"args":    []string{"mcp", "--host", "antigravity", "--role", "architect"},
					},
				},
			},
		},
		{
			ID:             "claude-code",
			Name:           "Claude Code",
			Role:           "architect",
			SupportedRoles: []string{"architect"},
			RoleLabel:      "架构师",
			Installed:      installedHosts["claude-code"],
			Online:         onlineHosts["claude-code"],
			PackageName:    "maesgate-plugin-claude-code-<ver>-<os>-<arch>.tar.gz",
			Summary:        "架构师宿主：部署架构师 Skill 与通用 MCP 配置，经本机 maesgate-agent 网关对接 Hub。",
			Steps: []string{
				"下载并解压对应平台的 Claude Code 插件包。",
				"运行安装命令，自动写入 Skill 与 ~/.claude.json。",
				"运行 maesgate-agent up 启动本机网关；在本页顶部绑定 Hub 后前往 Hub 控制台一键授权即可使用。",
			},
			Commands: []string{
				"mkdir -p /tmp/maesgate-claude && tar -xzf maesgate-plugin-claude-code-*.tar.gz -C /tmp/maesgate-claude --strip-components=1",
				"cd /tmp/maesgate-claude && ./maesgate-agent install --plugin . --role architect",
				"maesgate-agent up",
			},
			MCPConfigPath: "~/.claude.json",
			MCPSnippet: map[string]any{
				"mcpServers": map[string]any{
					"maesgate": map[string]any{
						"command": "maesgate-agent",
						"args":    []string{"mcp", "--host", "claude-code", "--role", "architect"},
					},
				},
			},
		},
		{
			ID:             "dsh",
			Name:           "DeepSeek Harness (DSH)",
			Role:           "executor",
			SupportedRoles: []string{"executor", "architect"},
			RoleLabel:      "执行器 / 架构师",
			Installed:      installedHosts["dsh"],
			Online:         onlineHosts["dsh"],
			PackageName:    "maesgate-plugin-dsh-<ver>-<os>-<arch>.tar.gz",
			Summary:        "双角色宿主且完全隔离互不冲突：执行器（web / desktop 多实例）与架构师使用独立的 Skill 目录、安装清单和 MCP 名称，可同时安装共存。",
			Steps: []string{
				"下载并解压对应平台的 DSH 插件包。",
				"按需安装角色（可同时安装且互不覆盖）：执行器用 --role executor，架构师用 --role architect。",
				"运行 maesgate-agent up 并重启 DSH Web / Desktop，即可在本页立刻看到在线客户端；绑定 Hub 后前往 Hub 控制台一键授权。",
			},
			Commands: []string{
				"mkdir -p /tmp/maesgate-dsh && tar -xzf maesgate-plugin-dsh-*.tar.gz -C /tmp/maesgate-dsh --strip-components=1",
				"# 作为执行器安装（自动部署桥接插件与本地软链）：",
				"cd /tmp/maesgate-dsh && ./maesgate-agent install --plugin . --role executor",
				"# 作为架构师安装（统一 /maesgate Skill 与 maesgate MCP，不影响执行器）：",
				"cd /tmp/maesgate-dsh && ./maesgate-agent install --plugin . --role architect",
				"maesgate-agent up",
			},
			MCPConfigPath: "~/.dsh/maesgate/mcp.json",
			MCPSnippet: map[string]any{
				"mcpServers": map[string]any{
					"maesgate": map[string]any{
						"command": "maesgate-agent",
						"args":    []string{"mcp", "--host", "dsh", "--role", "architect"},
					},
					"maesgate-executor": map[string]any{
						"command": "maesgate-agent",
						"args":    []string{"mcp", "--host", "dsh", "--role", "executor"},
					},
				},
			},
		},
		{
			ID:             "codex",
			Name:           "Codex",
			Role:           "executor",
			SupportedRoles: []string{"executor", "architect"},
			RoleLabel:      "执行器 / 架构师",
			Installed:      installedHosts["codex"],
			Online:         onlineHosts["codex"],
			PackageName:    "maesgate-plugin-codex-<ver>-<os>-<arch>.tar.gz",
			Summary:        "双角色宿主且完全隔离互不冲突：架构师统一使用 /maesgate Skill 与 maesgate MCP；执行器使用 maesgate-executor 并通过 maesgate-agent bridge up --host codex 手动拉起，可同时共存。",
			Steps: []string{
				"下载并解压对应平台的 Codex 插件包。",
				"按需安装角色（可同时安装且互不覆盖）：执行器用 --role executor，架构师用 --role architect。",
				"运行 maesgate-agent up；若作为执行器再运行 maesgate-agent bridge up --host codex，即可在本页看到在线客户端，绑定 Hub 后前往 Hub 控制台一键授权。",
			},
			Commands: []string{
				"mkdir -p /tmp/maesgate-codex && tar -xzf maesgate-plugin-codex-*.tar.gz -C /tmp/maesgate-codex --strip-components=1",
				"# 作为执行器安装（自动部署桥接、maesgate-executor Skill 与执行器 SDK）：",
				"cd /tmp/maesgate-codex && ./maesgate-agent install --plugin . --role executor",
				"maesgate-agent up && maesgate-agent bridge up --host codex",
				"# 作为架构师安装（统一 /maesgate Skill 与 maesgate MCP，不影响执行器）：",
				"cd /tmp/maesgate-codex && ./maesgate-agent install --plugin . --role architect",
			},
			MCPConfigPath: "~/.codex/config.toml",
			MCPSnippet: map[string]any{
				"mcp_servers": map[string]any{
					"maesgate": map[string]any{
						"command": "maesgate-agent",
						"args":    []string{"mcp", "--host", "codex", "--role", "architect"},
					},
					"maesgate-executor": map[string]any{
						"command": "maesgate-agent",
						"args":    []string{"mcp", "--host", "codex", "--role", "executor"},
					},
				},
			},
		},
		{
			ID:             "opencode",
			Name:           "OpenCode",
			Role:           "executor",
			SupportedRoles: []string{"executor", "architect"},
			RoleLabel:      "执行器 / 架构师",
			Installed:      installedHosts["opencode"],
			Online:         onlineHosts["opencode"],
			PackageName:    "maesgate-plugin-opencode-<ver>-<os>-<arch>.tar.gz",
			Summary:        "双角色宿主且完全隔离互不冲突：架构师统一使用 /maesgate Skill 与 maesgate MCP；执行器使用 maesgate-executor 并部署原生自动启动插件（~/.config/opencode/plugins/opencode-maesgate-bridge.ts），打开 OpenCode 即自动上线。",
			Steps: []string{
				"确认本机已安装 OpenCode（opencode --version）并配置好模型提供商。",
				"下载并解压对应平台的 OpenCode 插件包，按需执行 --role executor 或 --role architect 安装（可共存互不覆盖）。",
				"运行 maesgate-agent up 并启动 OpenCode（Desktop 或 CLI），原生插件会自动向本机 maesgate-agent 报到在线；无界面服务器场景也可运行 maesgate-agent bridge up --host opencode 手动拉起。",
			},
			Commands: []string{
				"mkdir -p /tmp/maesgate-opencode && tar -xzf maesgate-plugin-opencode-*.tar.gz -C /tmp/maesgate-opencode --strip-components=1",
				"# 作为执行器安装（自动部署原生启动插件、maesgate-executor Skill、桥接与 SDK）：",
				"cd /tmp/maesgate-opencode && ./maesgate-agent install --plugin . --role executor",
				"maesgate-agent up",
				"# 作为架构师安装（统一 /maesgate Skill 与 maesgate MCP，不影响执行器）：",
				"cd /tmp/maesgate-opencode && ./maesgate-agent install --plugin . --role architect",
			},
			MCPConfigPath: "~/.config/opencode/opencode.json",
			MCPSnippet: map[string]any{
				"mcp": map[string]any{
					"maesgate": map[string]any{
						"type":    "local",
						"command": []string{"maesgate-agent", "mcp", "--host", "opencode", "--role", "architect"},
						"enabled": true,
					},
					"maesgate-executor": map[string]any{
						"type":    "local",
						"command": []string{"maesgate-agent", "mcp", "--host", "opencode", "--role", "executor"},
						"enabled": true,
					},
				},
			},
		},
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"default_hub": ov.DefaultHub,
		"clients":     guides,
	})
}
