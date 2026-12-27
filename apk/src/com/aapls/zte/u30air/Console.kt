package com.aapls.zte.u30air

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.os.Build
import org.json.JSONObject
import java.util.concurrent.TimeUnit

class StartupReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED && intent.action != Intent.ACTION_MY_PACKAGE_REPLACED) return
        ConsoleService.start(context)
    }
}

internal class PanelState(data: JSONObject) {
    val pid = data.getInt("pid")
    val version = data.getLong("versionCode")
    val running = data.getBoolean("running")
    val port = data.getInt("port")
    val custom = data.getBoolean("customPassword")
    val gateway = data.optString("gateway")
    val notice = data.optString("notice")
}

internal object Console {
    private const val control = "exec /data/adb/zte-u30air-apk/active/bin/zte-u30air-tool -apk-control"

    private fun prefs(context: Context) = context.getSharedPreferences("zte-background", Context.MODE_PRIVATE)
    fun paused(context: Context) = prefs(context).getBoolean("paused", false)

    // Serialize explicit stops with the watchdog. Only the start button clears a manual stop.
    @Synchronized
    fun stop(context: Context) {
        check(runScript(context, true) == 0)
        check(prefs(context).edit().putBoolean("paused", true).commit()) { "无法保存停止状态" }
        context.stopService(Intent(context, ConsoleService::class.java))
    }

    @Synchronized
    fun start(context: Context, manual: Boolean = false): PanelState {
        check(manual || !paused(context)) { "核心已手动停止" }
        val pid = runScript(context, false)
        val result = command(context)
        check(result.pid == pid) { "核心服务正在切换，请稍后重试" }
        if (manual) check(prefs(context).edit().remove("paused").commit()) { "无法保存启动状态" }
        return result
    }

    private fun runScript(context: Context, stop: Boolean): Int {
        check(Build.MANUFACTURER == "ZTE" && Build.DEVICE == "U30Air" && Build.VERSION.SDK_INT == 33) {
            "此应用仅支持中兴 U30 Air（Android 13、arm64）"
        }
        val apk = context.packageCodePath
        check(apk.matches(Regex("""/data/app/[a-zA-Z0-9_./~=+-]+/base\.apk"""))) {
            "请将应用安装到设备内部存储"
        }
        val process = try {
            val action = if (stop) "stop" else "start"
            // A root UID alone still inherits Android's per-app /data mirrors.
            // The daemon and its children need the same mounts as the boot service.
            ProcessBuilder("su", "-M", "-c", "unzip -p '$apk' assets/start.sh | /system/bin/sh -s -- '$apk' $action")
                .redirectErrorStream(true).start()
        } catch (e: java.io.IOException) {
            error("启动控制台需要 Root，请检查 su 和应用授权")
        }
        return try {
            process.outputStream.close()
            check(process.waitFor(75, TimeUnit.SECONDS)) { "启动超时，请检查 Root 授权后重试" }
            val result = process.inputStream.bufferedReader().use { it.readText().trim() }
            result.toIntOrNull()?.takeIf { process.exitValue() == 0 && (if (stop) it == 0 else it > 1) }
                ?: error(if (result.startsWith("ZTE ")) result else "启动失败。请在 Magisk 的超级用户页面允许此应用使用 Root，确认存储空间充足后刷新。")
        } finally {
            process.destroy()
        }
    }

    // Only the fixed executable appears in the command line. Passwords go through
    // stdin and the root-only Unix socket even if the HTTP listener is disabled.
    @Synchronized
    fun command(context: Context, request: JSONObject = JSONObject().put("action", "status")): PanelState {
        val process = ProcessBuilder("su", "-c", control).start()
        val data = try {
            process.outputStream.bufferedWriter().use { it.write(request.toString()) }
            check(process.waitFor(35, TimeUnit.SECONDS) && process.exitValue() == 0) {
                "无法连接核心服务，请刷新并检查 Root 授权"
            }
            JSONObject(process.inputStream.bufferedReader().use { it.readText() })
        } finally {
            process.destroy()
        }
        if (data.has("error")) error(data.getString("error"))
        val result = PanelState(data)
        check(result.version == context.packageManager.getPackageInfo(context.packageName, 0).longVersionCode) {
            "核心服务版本与应用不一致，请重新打开应用"
        }
        return result
    }
}
