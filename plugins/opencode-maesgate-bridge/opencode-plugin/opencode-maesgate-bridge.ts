// opencode-maesgate-bridge.ts — MaesGate OpenCode v2 原生自动启动插件
// 安装路径: ~/.config/opencode/plugins/opencode-maesgate-bridge.ts
// OpenCode (Desktop / CLI) 启动时自动加载本插件，拉起 MaesGate 执行器桥接并向本机 maesgate-agent 报到在线。
import fs from "node:fs"
import os from "node:os"
import path from "node:path"
import { pathToFileURL } from "node:url"

export default {
  id: "maesgate.opencode-bridge",
  async setup(ctx: any) {
    if (
      process.env.MAESGATE_OPENCODE_MANAGED_CHILD === "1" ||
      process.env.MAESGATE_OPENCODE_PLUGIN_DISABLE === "1"
    ) {
      return () => {}
    }

    const home = String(process.env.HOME || process.env.USERPROFILE || os.homedir() || "").trim()
    const explicitEntry = String(process.env.MAESGATE_OPENCODE_BRIDGE_ENTRY || "").trim()
    const entryPath =
      explicitEntry ||
      path.join(home, ".opencode", "maesgate", "opencode-maesgate-bridge", "src", "native-plugin.js")

    if (!fs.existsSync(entryPath)) {
      return () => {}
    }

    try {
      const mod = await import(pathToFileURL(entryPath).href)
      if (typeof mod?.setupNativeOpenCodeBridge === "function") {
        return await mod.setupNativeOpenCodeBridge(ctx)
      }
    } catch {
      // 插件异常不得影响 OpenCode 宿主正常启动。
    }
    return () => {}
  },
}
