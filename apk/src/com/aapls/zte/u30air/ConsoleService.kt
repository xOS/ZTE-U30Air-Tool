package com.aapls.zte.u30air

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.os.IBinder
import android.util.Log
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

/** Keeps the root daemon independent of the lifetime of the console window. */
class ConsoleService : Service() {
    companion object {
        private const val channel = "zte-console"
        private const val notificationId = 1

        fun start(context: Context) {
            if (Console.paused(context)) return
            context.startForegroundService(Intent(context, ConsoleService::class.java))
        }
    }

    private val worker = Executors.newSingleThreadScheduledExecutor()
    private val statusIcon by lazy {
        packageManager.getServiceInfo(ComponentName(this, ConsoleService::class.java), 0).icon
    }
    private var lastStatus = ""
    private var failures = 0
    private var monitoring = false
    private var deployed = false
    private lateinit var notifications: NotificationManager

    override fun onCreate() {
        super.onCreate()
        notifications = getSystemService(NotificationManager::class.java)!!
        notifications.createNotificationChannel(
            NotificationChannel(channel, "ZTE 控制台", NotificationManager.IMPORTANCE_LOW)
        )
        startForeground(notificationId, notification("正在连接控制台"))
    }

    private fun notification(status: String): Notification {
        val open = PendingIntent.getActivity(this, 0, Intent(this, PanelActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        return Notification.Builder(this, channel).setContentTitle("ZTE-U30Air-Tool")
            .setSmallIcon(statusIcon).setContentText(status).setContentIntent(open)
            .setOngoing(true).setOnlyAlertOnce(true).build()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (!monitoring) {
            monitoring = true
            worker.scheduleWithFixedDelay(::monitor, 0, 60, TimeUnit.SECONDS)
        } else worker.execute(::monitor)
        return START_STICKY
    }

    private fun monitor() {
        if (Console.paused(this)) return stopSelf()
        try {
            val state = try {
                // Android may change base.apk's path even on same-version replacement.
                if (deployed) Console.command(this) else Console.start(this)
            } catch (e: Exception) {
                if (!deployed || e is InterruptedException) throw e
                Console.start(this)
            }
            deployed = true
            val status = if (state.running) "核心运行中 · 面板端口 ${state.port}" else "核心运行中 · 面板已关闭"
            if (failures != 0 || lastStatus != status) {
                notifications.notify(notificationId, notification(status))
                lastStatus = status
            }
            failures = 0
        } catch (e: InterruptedException) {
            Thread.currentThread().interrupt()
        } catch (e: Exception) {
            if (Console.paused(this)) return stopSelf()
            Log.e("ZTE", "控制台恢复失败", e)
            // Avoid repeated root prompts when authorization or prerequisites are missing.
            if (++failures >= 3) stopSelf()
            else notifications.notify(notificationId, notification("控制台未就绪，稍后重试"))
        }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onDestroy() {
        worker.shutdownNow()
        super.onDestroy()
    }
}
