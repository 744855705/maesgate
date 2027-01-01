package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/config"
	"github.com/744855705/maesgate/core/internal/daemon"
	"github.com/744855705/maesgate/core/internal/procutil"

	_ "modernc.org/sqlite"
)

// doctorCheck 是单条体检结果；fix_cmd 为空串表示无需修复。
type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	FixCmd string `json:"fix_cmd"`
}

// doctorSummary 汇总体检通过/警告/失败计数。
type doctorSummary struct {
	Pass int `json:"pass"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
}

// cmdDoctor 一键体检：二进制版本、守护可达与版本漂移、Admin Key、数据库、git、Managed Git 目录、执行器与配置。
// 2.0 纯分布式模式下服务端是纯控制面，不再探查用户业务工作区磁盘。
func cmdDoctor(args []string) int {
	fs := newCommand("doctor")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	home := daemon.HomeDir()
	checks := make([]doctorCheck, 0, 9)
	checks = append(checks, checkBinaryVersion())
	healthCheck, daemonOnline := checkDaemonHealth()
	checks = append(checks, healthCheck)
	checks = append(checks, checkHomeAndTokens(home))
	checks = append(checks, checkDatabase(home))
	checks = append(checks, checkGitToolchain())
	checks = append(checks, checkGitIdentity())
	checks = append(checks, checkManagedGit(home))
	checks = append(checks, checkExecutors(home, daemonOnline))
	checks = append(checks, checkConfigFile(home))
	summary := doctorSummary{}
	for _, check := range checks {
		switch check.Status {
		case "pass":
			summary.Pass++
		case "warn":
			summary.Warn++
		default:
			summary.Fail++
		}
	}
	return printJSON(map[string]any{
		"ok":      summary.Warn == 0 && summary.Fail == 0,
		"summary": summary,
		"checks":  checks,
	})
}

// checkBinaryVersion 汇报当前二进制版本与构建注入的 commit。
func checkBinaryVersion() doctorCheck {
	return doctorCheck{
		Name:   "binary_version",
		Status: "pass",
		Detail: fmt.Sprintf("version %s (commit %s)", daemon.Version, daemon.Commit),
	}
}

// checkDaemonHealth 探活守护进程并检测版本漂移；漂移时提示 maesgate restart。
func checkDaemonHealth() (doctorCheck, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	baseURL := daemon.BaseURL()
	info, ok := daemon.ProbeHealthInfo(ctx, baseURL)
	if !ok {
		return doctorCheck{
			Name:   "daemon_health",
			Status: "warn",
			Detail: fmt.Sprintf("daemon not reachable at %s", baseURL),
			FixCmd: "maesgate up",
		}, false
	}
	if daemon.VersionDrifted(info.Version) {
		return doctorCheck{
			Name:   "daemon_health",
			Status: "warn",
			Detail: fmt.Sprintf("daemon version %s differs from CLI %s (pid %d); run 'maesgate restart'", info.Version, daemon.Version, info.PID),
			FixCmd: "maesgate restart",
		}, true
	}
	return doctorCheck{
		Name:   "daemon_health",
		Status: "pass",
		Detail: fmt.Sprintf("daemon %s reachable at %s (pid %d)", info.Version, baseURL, info.PID),
	}, true
}

// checkHomeAndTokens 校验 home 目录与 2.0 Admin Key 文件权限（不再使用旧版 architect.token / executor.token）。
func checkHomeAndTokens(home string) doctorCheck {
	info, err := os.Stat(home)
	if err != nil || !info.IsDir() {
		return doctorCheck{
			Name:   "home_and_auth",
			Status: "fail",
			Detail: fmt.Sprintf("home directory %s is missing", home),
			FixCmd: "maesgate auth init",
		}
	}
	adminKeyPath := filepath.Join(home, "admin.key")
	keyInfo, keyErr := os.Stat(adminKeyPath)
	if keyErr != nil {
		return doctorCheck{
			Name:   "home_and_auth",
			Status: "warn",
			Detail: "admin.key not initialized yet (run `maesgate auth init`)",
			FixCmd: "maesgate auth init",
		}
	}
	if runtime.GOOS != "windows" && keyInfo.Mode().Perm()&0o077 != 0 {
		return doctorCheck{
			Name:   "home_and_auth",
			Status: "warn",
			Detail: fmt.Sprintf("admin.key permissions %o are too open (want 0600)", keyInfo.Mode().Perm()),
			FixCmd: fmt.Sprintf("chmod 600 %s", adminKeyPath),
		}
	}
	return doctorCheck{
		Name:   "home_and_auth",
		Status: "pass",
		Detail: "home directory and admin.key ok",
	}
}

// checkDatabase 校验 maesgate.db 存在且可打开并读取 journal_mode（WAL）。
func checkDatabase(home string) doctorCheck {
	path := filepath.Join(home, daemon.DBFileName)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return doctorCheck{
			Name:   "database",
			Status: "fail",
			Detail: "maesgate.db not found at " + path,
			FixCmd: "maesgate up",
		}
	}
	handle, err := sql.Open("sqlite", path)
	if err != nil {
		return doctorCheck{
			Name:   "database",
			Status: "fail",
			Detail: "open maesgate.db: " + err.Error(),
			FixCmd: "maesgate backup",
		}
	}
	defer func() { _ = handle.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var mode string
	if err := handle.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return doctorCheck{
			Name:   "database",
			Status: "fail",
			Detail: "maesgate.db is not readable: " + err.Error(),
			FixCmd: "maesgate backup",
		}
	}
	if !strings.EqualFold(strings.TrimSpace(mode), "wal") {
		return doctorCheck{
			Name:   "database",
			Status: "warn",
			Detail: fmt.Sprintf("maesgate.db opened (journal_mode=%s, want wal)", mode),
			FixCmd: "maesgate up",
		}
	}
	return doctorCheck{
		Name:   "database",
		Status: "pass",
		Detail: fmt.Sprintf("maesgate.db opened (journal_mode=%s)", mode),
	}
}

// checkGitToolchain 检查 git 命令可达。
func checkGitToolchain() doctorCheck {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--version")
	procutil.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return doctorCheck{
			Name:   "git_toolchain",
			Status: "fail",
			Detail: "git is not available: " + err.Error(),
			FixCmd: "install git",
		}
	}
	return doctorCheck{
		Name:   "git_toolchain",
		Status: "pass",
		Detail: strings.TrimSpace(string(out)),
	}
}

// checkGitIdentity 检查当前主机是否已配置真实 Git 提交身份（MAESGATE_GIT_USER_* 环境变量或全局 git config）。
func checkGitIdentity() doctorCheck {
	name := strings.TrimSpace(os.Getenv("MAESGATE_GIT_USER_NAME"))
	email := strings.TrimSpace(os.Getenv("MAESGATE_GIT_USER_EMAIL"))
	source := "env"
	if name == "" {
		name = gitConfigValue("user.name")
		source = "git_config"
	}
	if email == "" {
		email = gitConfigValue("user.email")
		source = "git_config"
	}
	if name == "" || email == "" {
		var missing []string
		if name == "" {
			missing = append(missing, "user.name")
		}
		if email == "" {
			missing = append(missing, "user.email")
		}
		return doctorCheck{
			Name:   "git_identity",
			Status: "fail",
			Detail: fmt.Sprintf("missing git commit identity (%s); MaesGate refuses synthetic fallback identities", strings.Join(missing, ", ")),
			FixCmd: `git config --global user.name "<Your Name>" && git config --global user.email "<you@example.com>"`,
		}
	}
	return doctorCheck{
		Name:   "git_identity",
		Status: "pass",
		Detail: fmt.Sprintf("%s <%s> (source=%s)", name, email, source),
	}
}

// gitConfigValue 读取全局 git config 的单个键值；未配置或 git 不可用返回空串。
func gitConfigValue(key string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--global", "--get", key)
	procutil.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// checkManagedGit 检查服务端 Managed Git 裸仓目录（<home>/git/repos）是否可用并统计仓库数。
func checkManagedGit(home string) doctorCheck {
	storeDir := filepath.Join(home, "git", "repos")
	info, err := os.Stat(storeDir)
	if err != nil || !info.IsDir() {
		return doctorCheck{
			Name:   "managed_git",
			Status: "warn",
			Detail: "managed git store not initialized yet at " + storeDir + " (run `maesgate up` to create it)",
			FixCmd: "maesgate up",
		}
	}
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		return doctorCheck{
			Name:   "managed_git",
			Status: "warn",
			Detail: "read managed git store: " + err.Error(),
			FixCmd: "maesgate up",
		}
	}
	repos := 0
	for _, entry := range entries {
		if entry.IsDir() && strings.HasSuffix(entry.Name(), ".git") {
			repos++
		}
	}
	return doctorCheck{
		Name:   "managed_git",
		Status: "pass",
		Detail: fmt.Sprintf("%s ready (%d bare repositories)", storeDir, repos),
	}
}

// checkExecutors 在守护在线时从本机 SQLite 统计在线/离线执行器数量。
func checkExecutors(home string, daemonOnline bool) doctorCheck {
	if !daemonOnline {
		return doctorCheck{
			Name:   "executors",
			Status: "warn",
			Detail: "daemon offline; executor count unavailable",
			FixCmd: "maesgate up",
		}
	}
	dbPath := filepath.Join(home, daemon.DBFileName)
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return doctorCheck{
			Name:   "executors",
			Status: "warn",
			Detail: "open db for executors: " + err.Error(),
			FixCmd: "maesgate up",
		}
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := conn.QueryContext(ctx, `SELECT status FROM executors`)
	if err != nil {
		return doctorCheck{
			Name:   "executors",
			Status: "warn",
			Detail: "query executors: " + err.Error(),
			FixCmd: "maesgate up",
		}
	}
	defer func() { _ = rows.Close() }()
	online, total := 0, 0
	for rows.Next() {
		var status string
		if scanErr := rows.Scan(&status); scanErr == nil {
			total++
			if status == "online" {
				online++
			}
		}
	}
	return doctorCheck{
		Name:   "executors",
		Status: "pass",
		Detail: fmt.Sprintf("%d online / %d offline", online, total-online),
	}
}

// checkConfigFile 校验 ~/.maesgate/config.json 合法性（缺失按默认配置视为通过）。
func checkConfigFile(home string) doctorCheck {
	path := filepath.Join(home, config.FileName)
	cfg, err := config.LoadFile(home)
	if err != nil {
		return doctorCheck{
			Name:   "config_file",
			Status: "fail",
			Detail: fmt.Sprintf("config %s invalid: %v", path, err),
			FixCmd: "maesgate config show",
		}
	}
	return doctorCheck{
		Name:   "config_file",
		Status: "pass",
		Detail: fmt.Sprintf("config %s valid (scope_enforcement=%s)", path, cfg.ScopeEnforcement),
	}
}
