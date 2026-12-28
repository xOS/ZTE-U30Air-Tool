package com.aapls.zte.u30air

import android.app.Activity
import android.app.AlertDialog
import android.content.ActivityNotFoundException
import android.content.ContentUris
import android.content.ContentValues
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.os.Environment
import android.os.StatFs
import android.provider.MediaStore.Downloads
import android.util.Base64
import android.webkit.*
import android.widget.Toast
import org.json.JSONArray
import java.net.HttpURLConnection
import java.net.URI
import kotlin.concurrent.thread

class ConsoleActivity : Activity() {
    private var browser: WebView? = null
    private var downloads: WebMessagePort? = null
    private var fileSelection: ValueCallback<Array<Uri>>? = null

    override fun onCreate(state: Bundle?) {
        setTheme(android.R.style.Theme_Material_Light_NoActionBar)
        super.onCreate(state)
        val port = intent.getIntExtra("port", 0)
        if (port !in 1024..65535) {
            finish()
            return
        }
        origin = "http://127.0.0.1:$port"
        open()
    }

    private lateinit var origin: String

    private fun showError(message: String?) {
        if (isFinishing || isDestroyed) return
        AlertDialog.Builder(this).setTitle("ZTE-U30Air-Tool").setMessage(message)
            .setPositiveButton("重试") { _, _ -> recreate() }
            .setNegativeButton("退出") { _, _ -> finish() }
            .setOnCancelListener { finish() }.show()
    }

    private fun local(uri: Uri) = uri.scheme == "http" && uri.authority == Uri.parse(origin).authority

    private fun open() {
        if (isFinishing || isDestroyed) return
        val page = try {
            WebView(this)
        } catch (e: RuntimeException) {
            showError("系统 WebView 不可用。可通过浏览器访问设备面板端口。")
            return
        }
        browser = page
        page.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            allowFileAccess = false
            allowContentAccess = false
        }
        page.webChromeClient = object : WebChromeClient() {
            @Suppress("DEPRECATION")
            override fun onShowFileChooser(view: WebView, callback: ValueCallback<Array<Uri>>,
                                           params: FileChooserParams): Boolean {
                fileSelection?.onReceiveValue(null)
                fileSelection = callback
                val multiple = params.mode == FileChooserParams.MODE_OPEN_MULTIPLE
                try {
                    val picker = params.createIntent().putExtra(Intent.EXTRA_ALLOW_MULTIPLE, multiple)
                    // B14 can deliver RESULT_CANCELED immediately when no picker
                    // is installed, clearing the callback before the fallback runs.
                    if (picker.resolveActivity(packageManager) == null) {
                        chooseDownload(callback, multiple)
                    } else {
                        startActivityForResult(picker, 1)
                    }
                } catch (e: ActivityNotFoundException) {
                    chooseDownload(callback, multiple)
                }
                return true
            }
        }
        page.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                val url = request.url
                if (local(url)) return false
                if (request.isForMainFrame && url.scheme in listOf("https", "http")) {
                    try {
                        startActivity(Intent(Intent.ACTION_VIEW, url).addCategory(Intent.CATEGORY_BROWSABLE))
                    } catch (e: ActivityNotFoundException) {
                        toast("未安装浏览器")
                    }
                }
                return true
            }

            override fun onPageFinished(view: WebView, url: String) {
                if (local(Uri.parse(url))) enableDownloads(view)
            }
        }
        setContentView(page)
        page.loadUrl("${origin}/")
    }

    // Some B14 builds ship MediaStore without DocumentsUI. Use only entries
    // visible to this app through scoped storage, without a root file picker.
    private fun chooseDownload(callback: ValueCallback<Array<Uri>>, multiple: Boolean) {
        fun finishSelection(result: Array<Uri>?) {
            if (fileSelection !== callback) return
            fileSelection = null
            callback.onReceiveValue(result)
        }
        thread {
            val files = mutableListOf<Pair<String, Uri>>()
            try {
                contentResolver.query(Downloads.EXTERNAL_CONTENT_URI,
                    arrayOf(Downloads._ID, Downloads.DISPLAY_NAME),
                    "${Downloads.IS_PENDING}=0", null, "${Downloads.DATE_ADDED} DESC")?.use { cursor ->
                    while (cursor.moveToNext()) {
                        files.add(cursor.getString(1) to ContentUris.withAppendedId(
                            Downloads.EXTERNAL_CONTENT_URI, cursor.getLong(0)))
                    }
                }
            } catch (_: Exception) {
                files.clear()
            }
            runOnUiThread {
                if (isDestroyed || isFinishing || fileSelection !== callback) return@runOnUiThread
                if (files.isEmpty()) {
                    finishSelection(null)
                    showPickerHint()
                    return@runOnUiThread
                }
                val names = files.map { it.first }.toTypedArray()
                val dialog = AlertDialog.Builder(this).setTitle("选择已下载的文件")
                    .setNegativeButton("取消") { _, _ -> finishSelection(null) }
                    .setOnCancelListener { finishSelection(null) }
                if (multiple) {
                    val checked = BooleanArray(files.size)
                    dialog.setMultiChoiceItems(names, checked) { _, i, value -> checked[i] = value }
                        .setPositiveButton("确定") { _, _ ->
                            finishSelection(files.filterIndexed { i, _ -> checked[i] }.map { it.second }.toTypedArray())
                        }
                } else {
                    dialog.setItems(names) { _, i -> finishSelection(arrayOf(files[i].second)) }
                }
                dialog.show()
            }
        }
    }

    private fun showPickerHint() {
        AlertDialog.Builder(this).setTitle("暂无可选文件")
            .setMessage("设备没有系统文件选择器，只能选择应用可读取的下载文件。可在手机或电脑浏览器中登录控制台，从本机上传。")
            .setPositiveButton("知道了", null).show()
    }

    // Android DownloadManager cannot read blob URLs. Transfer page-generated
    // files through an origin-scoped channel without a JavaScript interface.
    private fun enableDownloads(view: WebView) {
        downloads?.close()
        val (receiver, sender) = view.createWebMessageChannel()
        downloads = receiver
        receiver.setWebMessageCallback(object : WebMessagePort.WebMessageCallback() {
            override fun onMessage(port: WebMessagePort, message: WebMessage) {
                thread { save(message.data) }
            }
        })
        view.evaluateJavascript("""
            window.addEventListener('message', function zteExport(e) {
              if (e.data !== 'zte-export' || !e.ports.length) return;
              window.removeEventListener('message', zteExport);
              window.zteExportPort = e.ports[0];
              if (window.zteExportInstalled) return;
              window.zteExportInstalled = true;
              const click = HTMLAnchorElement.prototype.click;
              HTMLAnchorElement.prototype.click = function() {
                if (!this.download || !this.href.startsWith('blob:')) return click.call(this);
                const reader = new FileReader();
                reader.onload = () => window.zteExportPort.postMessage(
                  JSON.stringify([this.download, reader.result.split(',')[1]]));
                fetch(this.href).then(v => v.blob()).then(b => reader.readAsDataURL(b));
              };
            });
        """.trimIndent(), null)
        view.postWebMessage(WebMessage("zte-export", arrayOf(sender)), Uri.parse(origin))
    }

    private fun save(data: String?) {
        var file: Uri? = null
        var connection: HttpURLConnection? = null
        try {
            val export = JSONArray(requireNotNull(data))
            val name = export.getString(0)
            require(name.length in 1..255 && name != "." && name != ".." &&
                name.none { it == '/' || it == '\\' || it.isISOControl() })
            val stream = if (export.length() == 3) {
                // Keep large shared files out of the WebView's JavaScript heap.
                val url = export.getString(2)
                require(url.startsWith("$origin/v1/zte-files/content?") && local(Uri.parse(url)))
                val request = URI.create(url).toURL().openConnection() as HttpURLConnection
                connection = request
                request.instanceFollowRedirects = false
                request.connectTimeout = 10000
                request.readTimeout = 60000
                request.setRequestProperty("Cookie", requireNotNull(CookieManager.getInstance().getCookie(origin)))
                require(request.responseCode == 200 &&
                    request.getHeaderField("Content-Disposition")?.startsWith("attachment") == true)
                request.inputStream
            } else {
                require(name.endsWith(".zip") || name.endsWith(".json"))
                Base64.decode(export.getString(1), Base64.DEFAULT).inputStream()
            }
            val values = ContentValues().apply {
                put(Downloads.DISPLAY_NAME, name)
                val mime = MimeTypeMap.getSingleton().getMimeTypeFromExtension(name.substringAfterLast('.', "").lowercase())
                put(Downloads.MIME_TYPE, mime ?: "application/octet-stream")
                put(Downloads.IS_PENDING, 1)
            }
            stream.use { input ->
                val expected = connection?.contentLengthLong ?: -1L
                val storage = StatFs(Environment.getDataDirectory().path)
                fun checkSpace(remaining: Long) {
                    storage.restat(Environment.getDataDirectory().path)
                    if (storage.availableBytes - (512L shl 20) < remaining) {
                        throw InsufficientSpace()
                    }
                }
                checkSpace(maxOf(0L, expected))
                val target = checkNotNull(contentResolver.insert(Downloads.EXTERNAL_CONTENT_URI, values))
                file = target
                checkNotNull(contentResolver.openOutputStream(target)).use { out ->
                    var size = 0L
                    val buffer = ByteArray(128 * 1024)
                    while (true) {
                        val count = input.read(buffer)
                        if (count < 0) break
                        checkSpace(maxOf(count.toLong(), expected - size))
                        out.write(buffer, 0, count)
                        size += count
                    }
                    require(expected < 0 || expected == size)
                }
                values.clear()
                values.put(Downloads.IS_PENDING, 0)
                check(contentResolver.update(target, values, null, null) == 1)
            }
            toast("已保存到下载目录")
        } catch (e: Exception) {
            file?.let { runCatching { contentResolver.delete(it, null, null) } }
            toast(if (e is InsufficientSpace) "下载空间不足，需保留 512 MiB" else "保存失败")
        } finally {
            connection?.disconnect()
        }
    }

    private class InsufficientSpace : Exception()

    private fun toast(text: String) = runOnUiThread { Toast.makeText(this, text, Toast.LENGTH_SHORT).show() }

    @Suppress("DEPRECATION")
    override fun onBackPressed() {
        val view = browser
        if (view != null && view.canGoBack()) view.goBack() else super.onBackPressed()
    }

    @Suppress("DEPRECATION")
    override fun onActivityResult(request: Int, result: Int, data: Intent?) {
        super.onActivityResult(request, result, data)
        if (request == 1) {
            val clips = data?.clipData
            val files = if (result == RESULT_OK && clips != null) {
                Array(clips.itemCount) { clips.getItemAt(it).uri }
            } else WebChromeClient.FileChooserParams.parseResult(result, data)
            fileSelection?.onReceiveValue(files?.filter { it.scheme == "content" }?.toTypedArray())
            fileSelection = null
        }
    }

    override fun onDestroy() {
        fileSelection?.onReceiveValue(null)
        downloads?.close()
        browser?.destroy()
        super.onDestroy()
    }
}
