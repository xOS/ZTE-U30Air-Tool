package com.aapls.zte.u30air

import android.app.Activity
import android.app.AlertDialog
import android.content.ActivityNotFoundException
import android.content.ContentValues
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.provider.MediaStore.Downloads
import android.util.Base64
import android.webkit.*
import android.widget.Toast
import org.json.JSONArray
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
                try {
                    startActivityForResult(params.createIntent(), 1)
                } catch (e: ActivityNotFoundException) {
                    fileSelection = null
                    callback.onReceiveValue(null)
                    toast("未安装文件选择器")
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
        try {
            val export = JSONArray(requireNotNull(data))
            val name = export.getString(0)
            require(name.matches(Regex("""[^/\\]{1,160}\.(zip|json)""")))
            val bytes = Base64.decode(export.getString(1), Base64.DEFAULT)
            val values = ContentValues().apply {
                put(Downloads.DISPLAY_NAME, name)
                put(Downloads.MIME_TYPE, if (name.endsWith(".zip")) "application/zip" else "application/json")
                put(Downloads.IS_PENDING, 1)
            }
            file = checkNotNull(contentResolver.insert(Downloads.EXTERNAL_CONTENT_URI, values))
            checkNotNull(contentResolver.openOutputStream(file)).use { it.write(bytes) }
            values.clear()
            values.put(Downloads.IS_PENDING, 0)
            contentResolver.update(file, values, null, null)
            toast("已保存到下载目录")
        } catch (e: Exception) {
            file?.let { contentResolver.delete(it, null, null) }
            toast("保存失败")
        }
    }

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
            val files = WebChromeClient.FileChooserParams.parseResult(result, data)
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
