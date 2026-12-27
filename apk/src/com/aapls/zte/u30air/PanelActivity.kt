package com.aapls.zte.u30air

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.ActivityNotFoundException
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Intent
import android.content.pm.PackageManager
import android.content.res.ColorStateList
import android.graphics.Canvas
import android.graphics.Paint
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.RippleDrawable
import android.net.Uri
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.text.InputType
import android.view.Gravity
import android.view.View
import android.view.ViewGroup.LayoutParams.MATCH_PARENT
import android.view.ViewGroup.LayoutParams.WRAP_CONTENT
import android.view.WindowManager
import android.widget.*
import org.json.JSONObject
import kotlin.concurrent.thread

class PanelActivity : Activity() {
    private val ink = Color.rgb(28, 36, 49)
    private val muted = Color.rgb(90, 101, 118)
    private val accent = Color.rgb(3, 169, 244)
    private val danger = Color.rgb(203, 55, 51)
    private val surface = Color.rgb(243, 246, 250)
    private val green = Color.rgb(15, 121, 84)
    private var state: PanelState? = null
    private var busy = false
    private var requested = false
    private lateinit var content: LinearLayout

    private fun dp(value: Int) = (value * resources.displayMetrics.density).toInt()
    private fun shape(color: Int, radius: Int) = GradientDrawable().apply {
        setColor(color)
        cornerRadius = dp(radius).toFloat()
    }
    private fun View.pad(x: Int, y: Int) = setPadding(dp(x), dp(y), dp(x), dp(y))
    private fun label(value: String, size: Int, color: Int = ink, bold: Boolean = false) =
        TextView(this).apply {
            text = value
            textSize = size.toFloat()
            setTextColor(color)
            if (bold) setTypeface(Typeface.DEFAULT, Typeface.BOLD)
        }

    private fun row() = LinearLayout(this).apply { gravity = Gravity.CENTER_VERTICAL }
    private fun LinearLayout.grow(child: View) = addView(child, LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f))
    private fun column() = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
    private fun card() = column().apply {
        background = shape(Color.WHITE, 18).apply { setStroke(1, 0xffe2eaf2.toInt()) }
        elevation = dp(1).toFloat()
        pad(16, 12)
        content.addView(this, LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT).apply { topMargin = dp(14) })
    }

    private fun LinearLayout.icon(glyph: Glyph, color: Int, size: Int = 20, gap: Int = 10) {
        addView(PanelIcon(context, glyph, color), LinearLayout.LayoutParams(dp(size), dp(size)).apply {
            marginEnd = dp(gap)
        })
    }

    private fun View.tap(radius: Int, color: Int = Color.TRANSPARENT, action: () -> Unit) {
        background = RippleDrawable(ColorStateList.valueOf(0x190080cf), shape(color, radius), shape(Color.WHITE, radius))
        isEnabled = !busy
        isFocusable = true
        setOnClickListener { action() }
    }

    private fun LinearLayout.divider() {
        addView(View(context).apply { setBackgroundColor(0xffeaf0f6.toInt()) },
            LinearLayout.LayoutParams(MATCH_PARENT, 1).apply { marginStart = dp(30) })
    }

    private fun LinearLayout.setting(glyph: Glyph, color: Int, title: String, value: String, action: () -> Unit) {
        addView(row().apply {
            minimumHeight = dp(54)
            icon(glyph, color)
            grow(label(title, 15))
            addView(label(value, 13, muted).apply { pad(7, 0) })
            icon(Glyph.NEXT, 0xff95a1b0.toInt(), 16, 0)
            tap(10, action = action)
        })
    }

    private fun showSettings() = openSettings(
        Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName")))

    private fun confirmStop() {
        val dialog = AlertDialog.Builder(this).setTitle("停止核心服务？")
            .setMessage("Web 面板和后台任务将停止，中继或远程连接可能断开。重启设备后仍保持停止，需在此手动启动。")
            .setNegativeButton("取消", null)
            .setPositiveButton("停止核心") { _, _ ->
                perform { Console.stop(applicationContext); null }
            }.show()
        styleDialog(dialog, danger)
    }

    private fun styleDialog(dialog: AlertDialog, color: Int = accent) {
        dialog.window?.setBackgroundDrawable(shape(Color.WHITE, 20))
        dialog.getButton(AlertDialog.BUTTON_POSITIVE).setTextColor(color)
        dialog.getButton(AlertDialog.BUTTON_NEGATIVE).setTextColor(muted)
    }

    private fun EditText.styleField() {
        background = shape(surface, 12)
        backgroundTintList = null
        setTextColor(ink)
        setHintTextColor(muted)
        textSize = 15f
        pad(13, 12)
        minimumHeight = dp(48)
    }

    @Suppress("DEPRECATION") // Target device runs Android 13.
    override fun onCreate(saved: Bundle?) {
        setTheme(android.R.style.Theme_Material_Light_NoActionBar)
        super.onCreate(saved)
        window.statusBarColor = surface
        window.navigationBarColor = surface
        window.decorView.systemUiVisibility = View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR or View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR
        content = column().apply { pad(16, 20) }
        setContentView(ScrollView(this).apply {
            setBackgroundColor(surface)
            addView(content)
        })
        refresh()
    }

    private fun refresh() {
        if (Console.paused(this)) {
            state = null
            render()
        } else perform(refreshing = true) { Console.start(applicationContext) }
    }

    override fun onResume() {
        super.onResume()
        // The Web console can change the shared password while this activity is in the background.
        if (!busy && state != null) perform { Console.command(applicationContext) }
    }

    private fun perform(refreshing: Boolean = false, task: () -> PanelState?) {
        if (busy) return
        busy = true
        render()
        thread {
            val result = runCatching(task)
            runOnUiThread {
                if (isFinishing || isDestroyed) return@runOnUiThread
                busy = false
                result.onSuccess {
                    state = it
                    if (it == null) {
                        render()
                        return@onSuccess
                    }
                    runCatching { ConsoleService.start(this) }
                        .onFailure { toast("请检查应用的后台运行权限") }
                    render()
                    if (!requested) {
                        requested = true
                        requestBackgroundPermissions()
                    }
                }.onFailure {
                    if (refreshing) state = null
                    render(it.message ?: "无法连接核心服务，请重试")
                }
            }
        }
    }

    private fun render(error: String = "") {
        content.removeAllViews()
        val live = state
        val paused = Console.paused(this)
        val version = packageManager.getPackageInfo(packageName, 0).versionName
        content.addView(row().apply {
            addView(ImageView(context).apply {
                background = shape(Color.WHITE, 12)
                clipToOutline = true
                pad(2, 2)
                setImageResource(applicationInfo.icon)
            }, dp(40), dp(40))
            grow(column().apply {
                pad(10, 0)
                addView(label("ZTE U30 Air", 20, ink, true))
                addView(label("控制面板   ·   v$version", 12, muted))
            })
            addView(row().apply {
                gravity = Gravity.CENTER
                icon(Glyph.REFRESH, accent, 21, 0)
                contentDescription = "刷新状态"
                tap(24, Color.WHITE) { refresh() }
            }, dp(44), dp(44))
        })
        if (error.isNotBlank()) content.addView(label(error, 14, danger).apply { pad(4, 10) })

        card().apply {
            addView(row().apply {
                minimumHeight = dp(36)
                icon(Glyph.CPU, 0xff7857c8.toInt())
                grow(label("核心服务", 16, ink, true))
                val active = live != null && !busy
                val status = when {
                    busy -> "处理中"
                    paused -> "已停止"
                    live == null -> "未连接"
                    else -> "运行中"
                }
                addView(row().apply {
                    val tone = if (active) green else muted
                    background = shape(if (active) 0xffe5faef.toInt() else surface, 20)
                    pad(10, 5)
                    addView(View(context).apply { background = shape(if (active) 0xff00c951.toInt() else muted, 4) },
                        dp(7), dp(7))
                    addView(label(status, 12, tone, true).apply { setPadding(dp(6), 0, 0, 0) })
                })
            })
            addView(row().apply {
                minimumHeight = dp(50)
                val detail = when {
                    live != null -> "Root 已授权   ·   PID ${live.pid}"
                    paused -> "已暂停后台运行和自动启动"
                    else -> "请确认已授予 Root 权限"
                }
                grow(label(detail, 13, muted))
                val stop = live != null
                addView(label(if (stop) "停止核心" else "启动核心", 13, if (stop) danger else Color.WHITE, true).apply {
                    gravity = Gravity.CENTER
                    pad(16, 10)
                    minimumHeight = dp(40)
                    tap(24, if (stop) 0xffffefee.toInt() else accent) {
                        if (stop) confirmStop() else perform { Console.start(applicationContext, manual = true) }
                    }
                })
            })
        }

        if (live != null) webCard(live)
        card().apply {
            pad(16, 3)
            if (live != null) {
                setting(Glyph.PORT, accent, "监听端口", live.port.toString()) { editPort(live.port) }
                divider()
                setting(Glyph.LOCK, 0xffed8d00.toInt(), "登录密码", if (live.custom) "独立密码" else "使用原厂密码") {
                    editPassword()
                }
                divider()
            }
            val ready = getSystemService(PowerManager::class.java)?.isIgnoringBatteryOptimizations(packageName) == true &&
                checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED
            setting(Glyph.SHIELD, 0xff10b87a.toInt(), "通知与后台运行", if (ready) "已允许" else "去设置") { showSettings() }
        }
    }

    private fun webCard(live: PanelState) {
        val address = "http://${live.gateway.ifEmpty { "127.0.0.1" }}:${live.port}/"
        card().apply {
            addView(row().apply {
                icon(Glyph.GLOBE, accent)
                grow(label("Web 面板服务", 16, ink, true))
                addView(object : Switch(context) {
                    private val paint = Paint(Paint.ANTI_ALIAS_FLAG)
                    // Keep the native switch interaction and accessibility with the Web track geometry.
                    override fun onDraw(canvas: Canvas) {
                        val track = dp(46).toFloat()
                        val radius = dp(14).toFloat()
                        val start = (width - track) / 2
                        val mid = height / 2f
                        paint.color = if (isChecked) 0xff00c951.toInt() else 0xffb8c2d0.toInt()
                        canvas.drawRoundRect(start, mid - radius, start + track, mid + radius, radius, radius, paint)
                        paint.color = Color.WHITE
                        canvas.drawCircle(start + if (isChecked) track - radius else radius, mid, radius - dp(3), paint)
                    }
                }.apply {
                    contentDescription = "Web 面板服务"
                    isEnabled = !busy
                    isChecked = live.running
                    minimumHeight = dp(44)
                    switchMinWidth = dp(46)
                    setOnCheckedChangeListener { _, enabled ->
                        perform { Console.command(applicationContext, JSONObject().put("action", "enable").put("enabled", enabled)) }
                    }
                })
            })
            addView(label(live.notice.ifEmpty { "关闭后仅停止网页访问，核心服务继续运行。" }, 13, muted)
                .apply { setPadding(0, 0, 0, dp(8)) })
            if (live.running) {
                addView(row().apply {
                    pad(13, 0)
                    grow(label(address, 14, 0xff315a84.toInt(), true))
                    icon(Glyph.COPY, accent, 17, 5)
                    addView(label("复制", 13, 0xff117cbb.toInt(), true))
                    tap(12, 0xffedf6ff.toInt()) {
                        getSystemService(ClipboardManager::class.java)?.setPrimaryClip(ClipData.newPlainText("ZTE", address))
                        toast("已复制面板地址")
                    }
                }, LinearLayout.LayoutParams(MATCH_PARENT, dp(46)).apply { topMargin = dp(5) })
                addView(row().apply {
                    gravity = Gravity.CENTER
                    addView(label("打开完整控制台", 15, Color.WHITE, true).apply { pad(6, 0) })
                    icon(Glyph.OPEN, Color.WHITE, 18, 0)
                    tap(26, accent) {
                        startActivity(Intent(this@PanelActivity, ConsoleActivity::class.java).putExtra("port", live.port))
                    }
                }, LinearLayout.LayoutParams(MATCH_PARENT, dp(48)).apply { topMargin = dp(13); bottomMargin = dp(4) })
            }
        }
    }

    private fun editPort(port: Int) {
        val input = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            styleField()
            setText(port.toString())
            selectAll()
        }
        val form = column().apply { pad(22, 0); addView(input) }
        val dialog = AlertDialog.Builder(this).setTitle("监听端口").setView(form)
            .setMessage("可用范围 1024 至 65535，8080 为原厂保留。修改后请使用新地址登录。")
            .setPositiveButton("保存", null).setNegativeButton("取消", null).show()
        styleDialog(dialog)
        dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
            val value = input.text.toString().toIntOrNull() ?: 0
            if (value !in 1024..65535 || value == 8080) {
                input.error = "请输入有效端口，8080 为原厂保留"
                return@setOnClickListener
            }
            dialog.dismiss()
            perform { Console.command(applicationContext, JSONObject().put("action", "port").put("port", value)) }
        }
    }

    private fun editPassword() {
        val form = column().apply { pad(22, 0) }
        fun field(title: String) = EditText(this).apply {
            hint = title
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_PASSWORD
            isSaveEnabled = false
            styleField()
            form.addView(this, LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT).apply { topMargin = dp(8) })
        }
        val factory = field("当前原厂管理员密码")
        val password = field("新面板密码（8 至 64 字节）")
        val repeat = field("确认新面板密码")
        val dialog = AlertDialog.Builder(this).setTitle("独立登录密码").setView(ScrollView(this).apply { addView(form) })
            .setMessage("验证后加密保存原厂凭据，不修改原厂密码。原网页会话将退出。")
            .setPositiveButton("保存", null).setNegativeButton("取消", null).create()
        dialog.window?.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        dialog.show()
        styleDialog(dialog)
        dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
            if (factory.text.isEmpty()) {
                factory.error = "请输入原厂密码"
                return@setOnClickListener
            }
            val value = password.text.toString()
            if (value.toByteArray().size !in 8..64 || value.trim() != value || value == factory.text.toString()) {
                password.error = "请使用不同于原厂密码的 8 至 64 字节密码，首尾不能有空格"
                return@setOnClickListener
            }
            if (value != repeat.text.toString()) {
                repeat.error = "两次输入不一致"
                return@setOnClickListener
            }
            val request = JSONObject().put("action", "password").put("factory", factory.text.toString()).put("password", value)
            dialog.dismiss()
            perform { Console.command(applicationContext, request) }
        }
    }

    private fun toast(message: String) = Toast.makeText(this, message, Toast.LENGTH_SHORT).show()
    private fun requestBackgroundPermissions() {
        if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 2)
        } else {
            offerBatteryExemption()
        }
    }

    override fun onRequestPermissionsResult(request: Int, permissions: Array<out String>, results: IntArray) {
        super.onRequestPermissionsResult(request, permissions, results)
        if (request != 2 || isFinishing || isDestroyed) return
        if (results.firstOrNull() == PackageManager.PERMISSION_GRANTED) {
            offerBatteryExemption()
            return
        }
        AlertDialog.Builder(this).setTitle("后台通知未开启")
            .setMessage("允许通知后可在通知栏查看控制台状态。关闭通知仍可使用控制台。")
            .setPositiveButton("通知设置") { _, _ ->
                openSettings(Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                    .putExtra(Settings.EXTRA_APP_PACKAGE, packageName))
            }.setNegativeButton("跳过", null)
            .setOnDismissListener { offerBatteryExemption() }.show()
    }

    private fun offerBatteryExemption() {
        if (isFinishing || isDestroyed) return
        val power = getSystemService(PowerManager::class.java) ?: return
        val prefs = getSharedPreferences("zte-background", MODE_PRIVATE)
        if (power.isIgnoringBatteryOptimizations(packageName) || prefs.getBoolean("offered", false)) return
        prefs.edit().putBoolean("offered", true).apply()
        AlertDialog.Builder(this).setTitle("允许后台运行")
            .setMessage("可为控制台关闭电池优化，减少待机时健康检查被推迟的情况。此项可选。")
            .setPositiveButton("申请允许") { _, _ ->
                openSettings(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS,
                    Uri.parse("package:$packageName")))
            }.setNegativeButton("跳过", null).show()
    }

    private fun openSettings(intent: Intent) {
        try {
            startActivity(intent)
        } catch (e: ActivityNotFoundException) {
            toast("该固件未提供此设置入口")
        }
    }

}
