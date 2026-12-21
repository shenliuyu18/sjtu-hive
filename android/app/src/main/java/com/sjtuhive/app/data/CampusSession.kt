package com.sjtuhive.app.data

import android.content.Context
import android.webkit.CookieManager
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import kotlin.coroutines.resume
import kotlinx.coroutines.suspendCancellableCoroutine

/**
 * 用不显示的 WebView 走一次 jAccount SSO，把站点新下发的 cookie 收进 [HiveSession]。
 * jAccount 会话还有效时全程无需用户操作；失效后调用方再打开登录窗口。
 *
 * 所有续期（单站与全量）共用同一把锁串行执行：隐藏 WebView 只有一个，
 * 多路并发会互相替换 webViewClient、抢 loadUrl，把彼此的续期踩坏。
 * 成功判定以最终落点为准（见 [refreshSucceeded]）；确认落到登录页（含二次验证页）时
 * 清掉死票并置 [needsLogin]，界面据此引导用户重新登录，而不是静默失败后各模块反复报错。
 * 网络错误/超时不删登录态，只报失败。
 */
object CampusSession {
    private const val FULL_REFRESH_INTERVAL = 5 * 60 * 1000L
    private const val FULL_REFRESH_RETRY_INTERVAL = 20 * 1000L
    private val mainHosts = listOf(
        "my.sjtu.edu.cn",
        "calendar.sjtu.edu.cn",
        "i.sjtu.edu.cn",
        "v.sjtu.edu.cn",
        "pan.sjtu.edu.cn",
    )
    private const val VIDEO_HOME = "https://v.sjtu.edu.cn/jy-application-resourcemanage-ui/"
    private const val LOGIN_FORM_JS = """
(function(){
  try {
    if (document.querySelector('input[type="password"]')) return 'login';
    if (document.querySelector('#authJwglxtLoginURL')) return 'login';
    var text = (document.body && document.body.innerText) || '';
    if (text.indexOf('二次验证') >= 0 || text.indexOf('动态口令') >= 0 ||
        text.indexOf('短信验证码') >= 0 || text.indexOf('请输入密码') >= 0) return 'login';
  } catch (e) {}
  return 'ok';
})();
"""
    private const val VIDEO_JWT_JS = """
(function(){
  try {
    var stores = [sessionStorage, localStorage];
    for (var s = 0; s < stores.length; s++) {
      var store = stores[s];
      for (var i = 0; i < store.length; i++) {
        var key = store.key(i);
        if (!key) continue;
        var value = store.getItem(key);
        if (!value) continue;
        if (key.indexOf('UserState') >= 0) {
          try {
            var state = JSON.parse(value);
            if (state && state.token) return state.token;
          } catch (e) {}
        }
        if (key.indexOf('JWT_TOKEN') >= 0) return value;
      }
    }
  } catch (e) {}
  return '';
})();
"""

    @Volatile
    private var webView: WebView? = null
    private var lastFullRefreshSuccess = 0L
    private var lastFullRefreshAttempt = 0L
    private val mutex = Mutex()

    /** 静默续期确认票据失效（落到登录/二次验证页）时为 true，登录成功或续期成功后清掉。 */
    private val _needsLogin = MutableStateFlow(false)
    val needsLogin: StateFlow<Boolean> = _needsLogin

    fun attach(view: WebView) {
        webView = view
    }

    fun detach(view: WebView) {
        if (webView === view) webView = null
    }

    fun clearNeedsLogin() {
        _needsLogin.value = false
    }

    /** 续期单个站点；与 [refreshAll] 及其他单站续期串行，不会互相踩 WebView。 */
    suspend fun refresh(context: Context, host: String, timeoutMs: Long = 12_000): Boolean =
        mutex.withLock { refreshLocked(context, host, timeoutMs, skipSso = false) }

    private suspend fun refreshLocked(
        context: Context,
        host: String,
        timeoutMs: Long,
        skipSso: Boolean,
    ): Boolean {
        val view = webView ?: return false
        if (!HiveSession.isLoggedIn(context)) return false
        return try {
            withContext(Dispatchers.Main) {
                val before = HiveSession.store(context)[host].orEmpty()
                // 先收割 WebView 现有 cookie（可能含刚完成的新登录），再补缺失/更新的落盘值，
                // 避免旧 prefs 把新票覆盖回去。
                HiveSession.refreshFromWebView(context)
                HiveSession.restoreToWebView(context)
                var finalUrl: String? = null
                if (!skipSso) {
                    // 直接访问目标站点经常被跳去登录页；先让 jAccount 自己走一遍 SSO，
                    // 把新的 JAAuthCookie 种好，目标站点随后访问就能拿到有效会话。
                    finalUrl = loadAndWait(view, "https://jaccount.sjtu.edu.cn/jaccount/", timeoutMs)
                    // jAccount 域本身也可能是已登录的账号首页，必须看到登录表单/二次验证
                    // 才确认票据失效，绝不能仅凭域名就清票。
                    if (isLoginUrl(finalUrl) && confirmLoginForm(view)) {
                        // 确认落到登录/二次验证页：票据确实失效，清掉死票并通知界面。
                        HiveSession.refreshFromWebView(context)
                        HiveSession.invalidateAuthTicket(context)
                        _needsLogin.value = true
                        return@withContext false
                    }
                }
                finalUrl = loadAndWait(view, "https://$host/", timeoutMs)
                if (host == "i.sjtu.edu.cn") {
                    // 教学网需要先打开登录页再走 /jaccountlogin，才会下发新的 JSESSIONID。
                    loadAndWait(view, "https://i.sjtu.edu.cn/student/index.html", timeoutMs)
                    loadAndWait(view, "https://i.sjtu.edu.cn/jaccountlogin", timeoutMs)
                    finalUrl = loadAndWait(view, "https://i.sjtu.edu.cn/student/index.html", timeoutMs)
                }
                if (host == "v.sjtu.edu.cn") {
                    // 课堂视频的会话与 JWT 都在应用首页下发，只访问根域拿不到。
                    finalUrl = loadAndWait(view, VIDEO_HOME, timeoutMs)
                    var token: String? = null
                    repeat(6) {
                        if (token.isNullOrBlank()) {
                            delay(1000)
                            token = readJwt(view)
                        }
                    }
                    if (!token.isNullOrBlank()) ClassroomApi(context).saveJwt(token)
                }
                // 有的站点在页面加载完后再用脚本种 cookie，留一点时间。
                delay(600)
                HiveSession.refreshFromWebView(context)
                runCatching { CookieManager.getInstance().flush() }
                val after = HiveSession.store(context)[host].orEmpty()
                val loginForm = confirmLoginForm(view)
                val success = !loginForm && refreshSucceeded(host, finalUrl, before, after)
                if (success) {
                    _needsLogin.value = false
                } else if (loginForm && isLoginUrl(finalUrl)) {
                    HiveSession.invalidateAuthTicket(context)
                    _needsLogin.value = true
                }
                success
            }
        } catch (error: CancellationException) {
            throw error
        } catch (_: Exception) {
            // 网络/ WebView 异常只报失败，不删登录态。
            false
        }
    }

    /** 启动/回到前台时把所有主要站点续一遍，避免会话闲置过期后才被动补救。 */
    suspend fun refreshAll(context: Context, force: Boolean = false): Boolean {
        // 已有续期在跑时直接返回，避免冷启动多路触发排队把五站重复续好几遍。
        if (!mutex.tryLock()) return false
        try {
            // WebView 还没挂上（冷启动组合顺序）时不要占用节流窗口：
            // 直接返回 false，让调用方稍后能立即再试一次。
            if (webView == null || !HiveSession.isLoggedIn(context)) return false
            val now = System.currentTimeMillis()
            if (!force && now - lastFullRefreshSuccess < FULL_REFRESH_INTERVAL) return false
            // 失败只占一个短重试窗口，不消耗完整的成功节流期。
            if (!force && now - lastFullRefreshAttempt < FULL_REFRESH_RETRY_INTERVAL) return false
            lastFullRefreshAttempt = now
            var refreshed = false
            mainHosts.forEachIndexed { index, host ->
                // jAccount SSO 只需在第一站前走一次，后续站点直接访问即可，省掉四次重复跳转。
                val ok = refreshLocked(context, host, timeoutMs = 8_000, skipSso = index > 0)
                refreshed = ok || refreshed
                // 已确认需要重新登录时不必再把剩下站点挨个试一遍。
                if (_needsLogin.value) return refreshed
            }
            if (refreshed) lastFullRefreshSuccess = System.currentTimeMillis()
            return refreshed
        } finally {
            mutex.unlock()
        }
    }

    /**
     * 页面上是否真的有登录表单/二次验证/教学网登录按钮。
     * JS 读不到时返回 false（保守：不确认就不清票）。
     */
    private suspend fun confirmLoginForm(view: WebView): Boolean =
        withTimeoutOrNull(2_000) {
            suspendCancellableCoroutine { continuation ->
                view.evaluateJavascript(LOGIN_FORM_JS) { raw ->
                    if (!continuation.isActive) return@evaluateJavascript
                    continuation.resume(raw.orEmpty().contains("login"))
                }
            }
        } ?: false

    /** 读课堂 JWT；必须带超时，否则回调不回来会永久占死续期锁。 */
    private suspend fun readJwt(view: WebView): String? =
        withTimeoutOrNull(3_000) {
            suspendCancellableCoroutine { continuation ->
                view.evaluateJavascript(VIDEO_JWT_JS) { raw ->
                    if (!continuation.isActive) return@evaluateJavascript
                    val token = raw.orEmpty().trim().trim('"')
                    continuation.resume(token.takeIf { it.isNotEmpty() && it != "null" })
                }
            }
        }

    /**
     * 加载并等页面真正稳定下来，返回最终 URL（超时/主框架错误返回 null 或已落点）。
     * onPageFinished 在重定向链的每一跳都会触发，只等第一次会把中间页/登录页误判成完成；
     * 这里等到某个页面 finished 后 URL 在短暂静默期内不再变化才算完成。
     */
    private suspend fun loadAndWait(view: WebView, url: String, timeoutMs: Long): String? {
        val finished = CompletableDeferred<String?>()
        var lastFinishedUrl: String? = null
        view.webViewClient = object : WebViewClient() {
            override fun onPageFinished(view: WebView?, loaded: String?) {
                lastFinishedUrl = loaded ?: view?.url
            }

            override fun onReceivedError(
                view: WebView?,
                request: WebResourceRequest?,
                error: WebResourceError?,
            ) {
                // 主框架网络错误直接结束等待，不必耗满超时；也不据此删登录态。
                if (request?.isForMainFrame == true && !finished.isCompleted) {
                    finished.complete(null)
                }
            }
        }
        view.loadUrl(url)
        val deadline = System.currentTimeMillis() + timeoutMs
        var stableUrl: String? = null
        var stableSince = 0L
        while (System.currentTimeMillis() < deadline) {
            if (finished.isCompleted) return finished.await()
            val current = lastFinishedUrl
            val now = System.currentTimeMillis()
            if (current != null && current == view.url) {
                if (current != stableUrl) {
                    stableUrl = current
                    stableSince = now
                } else if (now - stableSince >= 500) {
                    return current
                }
            } else {
                stableUrl = null
            }
            delay(100)
        }
        // 超时：返回已知的最后落点（可能为 null），由成功判定保守处理。
        return lastFinishedUrl ?: view.url
    }
}
