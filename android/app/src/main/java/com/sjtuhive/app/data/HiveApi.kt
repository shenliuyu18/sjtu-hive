package com.sjtuhive.app.data

import android.content.Context
import android.webkit.CookieManager
import androidx.work.WorkManager
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.withContext
import okhttp3.Cookie
import okhttp3.CookieJar
import okhttp3.HttpUrl
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONObject
import java.util.concurrent.TimeUnit

/**
 * 会话存储：登录 WebView 里各个交大站点（my.sjtu / jaccount / calendar / i.sjtu / pan ...）
 * 的 cookie 按域落盘，之后 OkHttp 用同一份会话访问各站接口。
 *
 * 存储格式：host_cookies 为 SecureStore 加密后的 JSON（旧版明文 JSON 仍可读，下次写入时迁移）；
 * host_cookie_meta 单独存 cookie 属性（domain/path/expires/secure/httpOnly）与更新时刻，
 * 旧数据没有元数据时按 Path=/ 处理。所有读改写都在同一把锁内完成并 commit 落盘，
 * 避免多路并发互相覆盖、apply 异步落盘在进程被杀时丢票。
 */
object HiveSession {
    private const val FILE = "hive_session"
    private const val KEY_HOSTS = "host_cookies"
    private const val KEY_META = "host_cookie_meta"
    private const val KEY_HARVESTED = "host_harvested_at"
    private const val KEY_LEGACY = "cookies"
    private const val KEY_CORRUPT_BACKUP = "host_cookies_corrupt_backup"
    private const val ENC_PREFIX = "enc:v1:"

    private val lock = Any()

    /** 全局登录态：登录/登出/票据被确认失效时统一更新，界面不再各自维护一份。 */
    private val _loggedIn = MutableStateFlow(false)
    val loggedInFlow: StateFlow<Boolean> = _loggedIn

    /** 登录一次后可复用的交大站点。 */
    val campusHosts = listOf(
        "my.sjtu.edu.cn",
        "jaccount.sjtu.edu.cn",
        "calendar.sjtu.edu.cn",
        "i.sjtu.edu.cn",
        "pan.sjtu.edu.cn",
        "oc.sjtu.edu.cn",
        "canvas.sjtu.edu.cn",
        "shuiyuan.sjtu.edu.cn",
        "v.sjtu.edu.cn",
    )

    private fun prefs(context: Context) =
        context.applicationContext.getSharedPreferences(FILE, Context.MODE_PRIVATE)

    /** 读取整表（深拷贝，调用方改动不会影响内部）。解析失败时保留原始串备份，绝不静默整表覆写。 */
    fun store(context: Context): MutableMap<String, MutableMap<String, String>> =
        synchronized(lock) { readStoreLocked(context) }

    private fun readStoreLocked(context: Context): MutableMap<String, MutableMap<String, String>> {
        val prefs = prefs(context)
        val result = linkedMapOf<String, MutableMap<String, String>>()
        val rawStored = prefs.getString(KEY_HOSTS, null)
        val raw = when {
            rawStored.isNullOrBlank() -> null
            rawStored.startsWith(ENC_PREFIX) ->
                SecureStore.decrypt(context, rawStored.removePrefix(ENC_PREFIX))
                    .takeIf { it.isNotBlank() }
            else -> rawStored // 旧版明文 JSON，兼容读取
        }
        if (!rawStored.isNullOrBlank() && raw.isNullOrBlank() &&
            prefs.getString(KEY_CORRUPT_BACKUP, null) == null
        ) {
            // 解密失败（密钥失效等）：保留原始密文备份，不静默覆盖。
            prefs.edit().putString(KEY_CORRUPT_BACKUP, rawStored).commit()
        }
        if (!raw.isNullOrBlank()) {
            val parsed = runCatching {
                val root = JSONObject(raw)
                root.keys().forEach { host ->
                    val bucket = root.optJSONObject(host) ?: return@forEach
                    val cookies = linkedMapOf<String, String>()
                    bucket.keys().forEach { name ->
                        val value = bucket.optString(name)
                        if (value.isNotBlank()) cookies[name] = value
                    }
                    if (cookies.isNotEmpty()) result[host] = cookies
                }
                true
            }.getOrDefault(false)
            if (!parsed && prefs.getString(KEY_CORRUPT_BACKUP, null) == null) {
                // 整表解析失败：先把原始数据备份下来再返回空表，后续写入不会把证据冲掉。
                prefs.edit().putString(KEY_CORRUPT_BACKUP, rawStored).commit()
            }
        }
        // 旧版只把 my.sjtu 的 cookie 存成一条字符串，读到时补成按域格式。
        if (result.isEmpty()) {
            val legacy = parseCookieHeader(prefs.getString(KEY_LEGACY, null))
                .filterValues { it.isNotBlank() }.toMutableMap()
            if (legacy.isNotEmpty()) result["my.sjtu.edu.cn"] = legacy
        }
        // 已过期的 cookie 不再当有效票据用（元数据里有 expires 的才判，旧数据无元数据保留）。
        val meta = readMetaLocked(context)
        val now = System.currentTimeMillis()
        result.forEach { (host, bucket) ->
            bucket.keys.removeAll { name -> meta[host]?.get(name)?.isExpired(now) == true }
        }
        result.entries.removeAll { it.value.isEmpty() }
        return result
    }

    private fun readMetaLocked(context: Context): MutableMap<String, MutableMap<String, CookieMeta>> {
        val raw = prefs(context).getString(KEY_META, null)
        val result = linkedMapOf<String, MutableMap<String, CookieMeta>>()
        if (raw.isNullOrBlank()) return result
        runCatching {
            val root = JSONObject(raw)
            root.keys().forEach { host ->
                val bucket = root.optJSONObject(host) ?: return@forEach
                val metas = linkedMapOf<String, CookieMeta>()
                bucket.keys().forEach { name ->
                    val item = bucket.optJSONObject(name) ?: return@forEach
                    metas[name] = CookieMeta(
                        expiresAtMs = item.optLong("expires", Long.MAX_VALUE),
                        domain = item.optString("domain"),
                        path = item.optString("path", "/").ifBlank { "/" },
                        secure = item.optBoolean("secure"),
                        httpOnly = item.optBoolean("httpOnly"),
                        updatedAtMs = item.optLong("updatedAt"),
                    )
                }
                if (metas.isNotEmpty()) result[host] = metas
            }
        }
        return result
    }

    fun cookieMeta(context: Context): Map<String, Map<String, CookieMeta>> =
        synchronized(lock) { readMetaLocked(context) }

    private fun writeLocked(
        context: Context,
        store: Map<String, Map<String, String>>,
        meta: Map<String, Map<String, CookieMeta>>,
        harvested: Map<String, Long>? = null,
    ) {
        val root = JSONObject()
        store.forEach { (host, cookies) ->
            if (cookies.isEmpty()) return@forEach
            val bucket = JSONObject()
            cookies.forEach { (name, value) -> if (value.isNotBlank()) bucket.put(name, value) }
            if (bucket.length() > 0) root.put(host, bucket)
        }
        val metaRoot = JSONObject()
        meta.forEach { (host, metas) ->
            val bucket = JSONObject()
            metas.forEach { (name, item) ->
                // 只保留仍在表里的 cookie 的元数据，避免无限膨胀。
                if (store[host]?.containsKey(name) != true) return@forEach
                bucket.put(
                    name,
                    JSONObject()
                        .put("expires", item.expiresAtMs)
                        .put("domain", item.domain)
                        .put("path", item.path)
                        .put("secure", item.secure)
                        .put("httpOnly", item.httpOnly)
                        .put("updatedAt", item.updatedAtMs),
                )
            }
            if (bucket.length() > 0) metaRoot.put(host, bucket)
        }
        val editor = prefs(context).edit()
            .putString(KEY_HOSTS, ENC_PREFIX + SecureStore.encrypt(context, root.toString()))
            .putString(KEY_META, metaRoot.toString())
            .remove(KEY_LEGACY)
        if (harvested != null) {
            val harvestedRoot = JSONObject()
            harvested.forEach { (host, at) -> harvestedRoot.put(host, at) }
            editor.putString(KEY_HARVESTED, harvestedRoot.toString())
        }
        // 会话票据必须同步落盘：apply 在进程被杀时会丢，表现为“刚登录又掉线”。
        editor.commit()
        _loggedIn.value = hasAuthTicket(store)
    }

    private fun readHarvestedLocked(context: Context): MutableMap<String, Long> {
        val raw = prefs(context).getString(KEY_HARVESTED, null)
        val result = mutableMapOf<String, Long>()
        if (!raw.isNullOrBlank()) {
            runCatching {
                val root = JSONObject(raw)
                root.keys().forEach { host -> result[host] = root.optLong(host) }
            }
        }
        return result
    }

    fun saveStore(context: Context, store: Map<String, Map<String, String>>) {
        synchronized(lock) {
            val now = System.currentTimeMillis()
            val old = readStoreLocked(context)
            val meta = readMetaLocked(context)
            // 值发生变化的 cookie 更新 updatedAt，供 restore 判断谁更新。
            store.forEach { (host, cookies) ->
                cookies.forEach { (name, value) ->
                    if (old[host]?.get(name) != value) {
                        val bucket = meta.getOrPut(host) { mutableMapOf() }
                        bucket[name] = (bucket[name] ?: CookieMeta()).copy(updatedAtMs = now)
                    }
                }
            }
            writeLocked(context, store, meta)
        }
    }

    /**
     * 原子读改写：transform 拿到当前表与元数据，返回是否需要落盘。
     * CookieJar 等并发写入方必须走这里，避免各自读旧表再整表覆盖。
     */
    fun update(
        context: Context,
        transform: (
            MutableMap<String, MutableMap<String, String>>,
            MutableMap<String, MutableMap<String, CookieMeta>>,
        ) -> Boolean,
    ) {
        synchronized(lock) {
            val store = readStoreLocked(context)
            val meta = readMetaLocked(context)
            if (transform(store, meta)) writeLocked(context, store, meta)
        }
    }

    /** jAccount 登录成功才会下发非空 JAAuthCookie；匿名访问也会拿到 JSESSIONID，不能据此判登录。 */
    fun isLoggedIn(context: Context): Boolean {
        val loggedIn = hasAuthTicket(store(context))
        _loggedIn.value = loggedIn
        return loggedIn
    }

    /** 把 WebView 里已登录的 cookie 全部搬到按域存储，供 OkHttp 复用会话。 */
    fun refreshFromWebView(context: Context) {
        val manager = runCatching { CookieManager.getInstance() }.getOrNull() ?: return
        // 先在锁外探测 WebView（可能较慢），再在锁内合并，避免长时间占锁。
        val probed = linkedMapOf<String, MutableMap<String, String>>()
        campusHosts.forEach { host ->
            val bucket = linkedMapOf<String, String>()
            cookieProbePaths(host).forEach { probePath ->
                val header = runCatching { manager.getCookie("https://$host$probePath") }.getOrNull()
                    ?: return@forEach
                parseCookieHeader(header).forEach { (name, value) -> bucket[name] = value }
            }
            probed[host] = bucket
        }
        synchronized(lock) {
            val current = readStoreLocked(context)
            val meta = readMetaLocked(context)
            val harvested = readHarvestedLocked(context)
            val now = System.currentTimeMillis()
            var changed = false
            probed.forEach { (host, cookies) ->
                harvested[host] = now
                val bucket = current.getOrPut(host) { mutableMapOf() }
                val before = HashMap(bucket)
                if (mergeCookieHeader(bucket, cookies)) changed = true
                bucket.forEach { (name, value) ->
                    if (before[name] != value) {
                        val metas = meta.getOrPut(host) { mutableMapOf() }
                        metas[name] = (metas[name] ?: CookieMeta()).copy(updatedAtMs = now)
                    }
                }
                if (bucket.isEmpty()) current.remove(host)
            }
            // 即使值没变也要更新收割时刻，restore 才能判断 WebView 侧是否更新。
            writeLocked(context, current, meta, harvested)
            if (!changed) _loggedIn.value = hasAuthTicket(current)
        }
        // 让 WebView 的 cookie 立刻落盘，进程被杀后静默 SSO 还能接着用。
        runCatching { manager.flush() }
    }

    /**
     * 进程重启后 WebView 可能已经丢掉会话 Cookie；把落盘的 Cookie 写回去，
     * 隐藏 WebView 的静默 SSO 才能继续工作。
     * 只补缺失的、或落盘值明显更新（OkHttp 刚轮换）的 cookie：
     * 用户刚在可见窗口完成的新登录绝不能被旧 prefs 覆盖回去。
     */
    fun restoreToWebView(context: Context) {
        val manager = runCatching { CookieManager.getInstance() }.getOrNull() ?: return
        val store: Map<String, Map<String, String>>
        val meta: Map<String, Map<String, CookieMeta>>
        val harvested: Map<String, Long>
        synchronized(lock) {
            store = readStoreLocked(context)
            meta = readMetaLocked(context)
            harvested = readHarvestedLocked(context)
        }
        var written = 0
        store.forEach { (host, cookies) ->
            val url = "https://$host/"
            val existing = parseCookieHeader(
                runCatching { manager.getCookie(url) }.getOrNull(),
            )
            cookies.forEach { (name, value) ->
                val item = meta[host]?.get(name)
                if (!shouldRestoreCookie(
                        webViewValue = existing[name],
                        storedValue = value,
                        metaUpdatedAtMs = item?.updatedAtMs ?: 0L,
                        harvestedAtMs = harvested[host] ?: 0L,
                    )
                ) {
                    return@forEach
                }
                val path = item?.path?.takeIf { it.startsWith("/") } ?: "/"
                val domainAttr = item?.domain?.takeIf { it.isNotBlank() }
                    ?.let { "; Domain=$it" }.orEmpty()
                val secureAttr = if (item?.secure == true) "; Secure" else ""
                runCatching {
                    manager.setCookie(url, "$name=$value; Path=$path$domainAttr$secureAttr")
                }
                written++
            }
        }
        if (written > 0) runCatching { manager.flush() }
    }

    /**
     * 确认票据已失效（静默续期落到登录页）时只清 jAccount 票据：
     * 界面随即回到未登录并引导重新登录，而不是拿着死票在各模块反复报错。
     * 网络失败绝不能走这里——没确认失效就不删登录态。
     */
    fun invalidateAuthTicket(context: Context) {
        update(context) { store, _ -> removeAuthTicket(store) }
    }

    fun clear(context: Context) {
        synchronized(lock) {
            prefs(context).edit().clear().commit()
            _loggedIn.value = false
        }
    }

    /**
     * 退出登录：清主会话 + 由 jAccount 派生的模块令牌（云盘/课堂 JWT/传承/Canvas token），
     * 并取消依赖登录态的后台任务，避免换账号后串到上一个人的数据。
     * 邮箱、选课社区是独立凭据且各自有退出入口，不在此清除。
     */
    fun clearAll(context: Context) {
        clear(context)
        val app = context.applicationContext
        listOf("hive_cloudpan", "hive_classroom", "hive_share", "hive_canvas").forEach { name ->
            runCatching {
                app.getSharedPreferences(name, Context.MODE_PRIVATE).edit().clear().commit()
            }
        }
        runCatching {
            val work = WorkManager.getInstance(app)
            work.cancelUniqueWork("hive-notifications")
            work.cancelUniqueWork("hive-notifications-now")
            work.cancelUniqueWork("hive-background-sync")
        }
    }

    fun removeHost(context: Context, host: String) {
        update(context) { store, meta ->
            val removed = store.remove(host) != null
            meta.remove(host)
            removed
        }
    }

    /** 只删某个域下名字匹配的 cookie（如教学网的 JSESSIONID），不整桶删除。 */
    fun removeCookies(context: Context, host: String, predicate: (String) -> Boolean) {
        update(context) { store, meta ->
            val bucket = store[host] ?: return@update false
            val names = bucket.keys.filter(predicate)
            names.forEach { name ->
                bucket.remove(name)
                meta[host]?.remove(name)
            }
            if (bucket.isEmpty()) store.remove(host)
            names.isNotEmpty()
        }
    }
}

private fun cookieProbePaths(host: String): List<String> = when (host) {
    "v.sjtu.edu.cn" -> listOf("/", "/jy-application-resourcemanage/", "/jy-application-resourcemanage-ui/")
    "i.sjtu.edu.cn" -> listOf("/", "/student/", "/xtgl/")
    "my.sjtu.edu.cn" -> listOf("/", "/ui/", "/api/")
    "calendar.sjtu.edu.cn", "pan.sjtu.edu.cn" -> listOf("/", "/api/")
    else -> listOf("/")
}

internal fun parseCookieHeader(header: String?): Map<String, String> =
    header.orEmpty().split(";").mapNotNull { part ->
        val trimmed = part.trim()
        val index = trimmed.indexOf('=')
        if (index <= 0) null else trimmed.substring(0, index) to trimmed.substring(index + 1)
    }.toMap()

/** 按域读取、并把响应 Set-Cookie（含删除语义与属性）合并回存储的 CookieJar。 */
class HiveCookieJar(context: Context) : CookieJar {
    private val appContext = context.applicationContext

    override fun loadForRequest(url: HttpUrl): List<Cookie> {
        val store = HiveSession.store(appContext)
        val meta = HiveSession.cookieMeta(appContext)
        val host = url.host
        val match = store.keys
            .filter { host == it || host.endsWith(".$it") }
            .maxByOrNull { it.length } ?: return emptyList()
        val now = System.currentTimeMillis()
        return store[match].orEmpty().mapNotNull { (name, value) ->
            val item = meta[match]?.get(name)
            if (item?.isExpired(now) == true) return@mapNotNull null
            // 有 path 元数据时按 path 匹配，避免子路径 cookie 被带到不该去的接口。
            val path = item?.path?.takeIf { it.startsWith("/") } ?: "/"
            if (path != "/" && !url.encodedPath.startsWith(path)) return@mapNotNull null
            runCatching {
                Cookie.Builder()
                    .name(name)
                    .value(value)
                    .hostOnlyDomain(host)
                    .path(path)
                    .apply {
                        if (item != null && item.expiresAtMs != Long.MAX_VALUE) {
                            expiresAt(item.expiresAtMs)
                        }
                        if (item?.secure == true) secure()
                        if (item?.httpOnly == true) httpOnly()
                    }
                    .build()
            }.getOrNull()
        }
    }

    override fun saveFromResponse(url: HttpUrl, cookies: List<Cookie>) {
        if (cookies.isEmpty()) return
        val now = System.currentTimeMillis()
        val raw = cookies.map { cookie ->
            RawCookie(
                name = cookie.name,
                value = cookie.value,
                expiresAtMs = cookie.expiresAt,
                domain = if (cookie.hostOnly) "" else cookie.domain,
                path = cookie.path,
                secure = cookie.secure,
                httpOnly = cookie.httpOnly,
            )
        }
        HiveSession.update(appContext) { store, meta ->
            val bucket = store.getOrPut(url.host) { mutableMapOf() }
            val metas = meta.getOrPut(url.host) { mutableMapOf() }
            val changed = applySetCookies(bucket, raw, now)
            raw.forEach { cookie ->
                if (cookie.isDeletion(now)) {
                    metas.remove(cookie.name)
                } else if (bucket.containsKey(cookie.name)) {
                    metas[cookie.name] = CookieMeta(
                        expiresAtMs = cookie.expiresAtMs,
                        domain = cookie.domain,
                        path = cookie.path,
                        secure = cookie.secure,
                        httpOnly = cookie.httpOnly,
                        updatedAtMs = now,
                    )
                }
            }
            if (bucket.isEmpty()) store.remove(url.host)
            changed
        }
    }
}

/** 共用 OkHttp 客户端：带上校园会话 cookie。 */
object HiveHttp {
    private val clients = mutableMapOf<String, OkHttpClient>()
    private val apiClients = mutableMapOf<String, OkHttpClient>()

    const val USER_AGENT =
        "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Mobile Safari/537.36"

    data class HttpResult(val code: Int, val url: String, val body: String)

    /**
     * 传输用客户端（下载/上传/图片）：不设 callTimeout，避免大文件被整调用超时掐断；
     * 靠 connect/read/write 超时兜底卡死连接。
     */
    @Synchronized
    fun client(context: Context): OkHttpClient {
        val key = context.applicationContext.packageName
        return clients.getOrPut(key) {
            OkHttpClient.Builder()
                .cookieJar(HiveCookieJar(context))
                .connectTimeout(20, TimeUnit.SECONDS)
                .readTimeout(45, TimeUnit.SECONDS)
                .writeTimeout(45, TimeUnit.SECONDS)
                .followRedirects(true)
                .build()
        }
    }

    /** 接口用客户端：整调用超时，避免重定向链/慢响应把续期与页面加载无限拖住。 */
    @Synchronized
    private fun apiClient(context: Context): OkHttpClient {
        val key = context.applicationContext.packageName
        return apiClients.getOrPut(key) {
            client(context).newBuilder()
                .callTimeout(75, TimeUnit.SECONDS)
                .build()
        }
    }

    suspend fun raw(
        context: Context,
        url: String,
        referer: String,
        method: String = "GET",
        origin: String? = null,
        jsonBody: String? = null,
        form: Map<String, String>? = null,
        headers: Map<String, String> = emptyMap(),
    ): HttpResult = withContext(Dispatchers.IO) {
        val requestBody = when {
            jsonBody != null -> jsonBody.toRequestBody("application/json".toMediaType())
            form != null -> okhttp3.FormBody.Builder().apply {
                form.forEach { (name, value) -> add(name, value) }
            }.build()
            else -> null
        }
        val builder = Request.Builder()
            .url(url)
            .header("Referer", referer)
            .header("X-Requested-With", "XMLHttpRequest")
            .header("Accept", "application/json, text/plain, */*")
            .header("User-Agent", USER_AGENT)
        if (origin != null) builder.header("Origin", origin)
        headers.forEach { (name, value) -> builder.header(name, value) }
        if (requestBody == null) {
            if (method.equals("GET", ignoreCase = true)) {
                builder.get()
            } else if (
                method.equals("POST", ignoreCase = true) ||
                method.equals("PUT", ignoreCase = true) ||
                method.equals("PATCH", ignoreCase = true)
            ) {
                builder.method(method, ByteArray(0).toRequestBody(null))
            } else {
                builder.method(method, null)
            }
        } else {
            builder.method(method, requestBody)
        }
        apiClient(context).newCall(builder.build()).execute().use { response ->
            HttpResult(
                code = response.code,
                url = response.request.url.toString(),
                body = response.body?.string().orEmpty(),
            )
        }
    }

    suspend fun get(
        context: Context,
        url: String,
        referer: String,
        acceptJson: Boolean = true,
        headers: Map<String, String> = emptyMap(),
    ): String = withContext(Dispatchers.IO) {
        val builder = Request.Builder()
            .url(url)
            .header("Referer", referer)
            .header("X-Requested-With", "XMLHttpRequest")
            .header("Accept", if (acceptJson) "application/json, text/plain, */*" else "*/*")
            .header("User-Agent", USER_AGENT)
        headers.forEach { (name, value) -> builder.header(name, value) }
        val request = builder.build()
        apiClient(context).newCall(request).execute().use { response ->
            // 只有 401 是登录失效；403 是权限问题，不能一律当掉线（更不能据此删票）。
            if (isAuthFailureCode(response.code)) {
                throw CampusAuthException("登录已失效，请重新登录")
            }
            if (response.code == 403) error("没有访问权限（HTTP 403）")
            if (!response.isSuccessful) error("HTTP ${response.code}")
            response.body?.string() ?: error("空响应")
        }
    }

    suspend fun postForm(
        context: Context,
        url: String,
        referer: String,
        origin: String,
        fields: Map<String, String>,
    ): String = withContext(Dispatchers.IO) {
        val form = okhttp3.FormBody.Builder().apply {
            fields.forEach { (name, value) -> add(name, value) }
        }.build()
        val request = Request.Builder()
            .url(url)
            .post(form)
            .header("Referer", referer)
            .header("Origin", origin)
            .header("X-Requested-With", "XMLHttpRequest")
            .header("Accept", "application/json, text/plain, */*")
            .header("User-Agent", USER_AGENT)
            .build()
        apiClient(context).newCall(request).execute().use { response ->
            if (isAuthFailureCode(response.code)) {
                throw CampusAuthException("登录已失效，请重新登录")
            }
            if (response.code == 403) error("没有访问权限（HTTP 403）")
            if (!response.isSuccessful) error("HTTP ${response.code}")
            response.body?.string() ?: error("空响应")
        }
    }

    /** 下载到本地文件（预签名地址不需要 Cookie，仍复用同一客户端）。 */
    suspend fun download(
        context: Context,
        url: String,
        target: java.io.File,
        onProgress: (Long, Long) -> Unit = { _, _ -> },
        expectedSize: Long = -1,
    ): java.io.File = withContext(Dispatchers.IO) {
        val request = Request.Builder()
            .url(url)
            .header("User-Agent", USER_AGENT)
            .build()
        client(context).newCall(request).execute().use { response ->
            if (!response.isSuccessful) error("下载失败：HTTP ${response.code}")
            val body = response.body ?: error("下载内容为空")
            val total = body.contentLength()
            target.parentFile?.mkdirs()
            body.byteStream().use { input ->
                target.outputStream().use { output ->
                    val buffer = ByteArray(64 * 1024)
                    var written = 0L
                    while (true) {
                        val read = input.read(buffer)
                        if (read <= 0) break
                        output.write(buffer, 0, read)
                        written += read
                        onProgress(written, total)
                    }
                    // 服务器提前断流时 read 会正常返回 -1，必须校验长度，
                    // 否则残缺的 MP4（moov 在尾部）会被当成下载成功，播放时报 Source error。
                    // chunked 传输没有 contentLength，用云盘列表给出的文件大小兜底。
                    val expect = if (total > 0) total else expectedSize
                    if (expect > 0 && written != expect) {
                        target.delete()
                        error("下载不完整（${written / 1024 / 1024}MB / ${expect / 1024 / 1024}MB），请重试")
                    }
                }
            }
        }
        target
    }
}

/** org.json 把 JSON null 读成字符串 "null"，这里统一成空串。 */
internal fun JSONObject.text(key: String): String {
    if (!has(key) || isNull(key)) return ""
    return optString(key).trim().takeUnless { it == "null" }.orEmpty()
}

data class PortalGroup(val id: String, val name: String, val isGroup: Boolean, val unread: Int)

data class PortalMessage(
    val id: String,
    val title: String,
    val body: String,
    val source: String,
    val createdAt: String,
    val url: String?,
)

/** 交我办 / 教学网接口。接口形态与桌面端验证过的一致。 */
class HiveApi(private val context: Context) {

    suspend fun groups(): List<PortalGroup> {
        val body = HiveHttp.get(
            context,
            "https://my.sjtu.edu.cn/api/jwbmessage/group?key=&page=0&pageSize=30&read=false",
            "https://my.sjtu.edu.cn/ui/message/",
        )
        val root = JSONObject(body)
        if (!root.optBoolean("success")) error(root.optString("message", "交我办返回失败"))
        val entities = root.optJSONArray("entities") ?: return emptyList()
        return (0 until entities.length()).mapNotNull { index ->
            val item = entities.optJSONObject(index) ?: return@mapNotNull null
            PortalGroup(
                id = item.text("groupId"),
                name = item.text("groupName"),
                isGroup = item.optBoolean("isGroup"),
                unread = item.optInt("unreadNum"),
            )
        }
    }

    suspend fun messages(group: PortalGroup, limit: Int = 30): List<PortalMessage> {
        val path = "https://my.sjtu.edu.cn/api/jwbmessage/messagelist?groupId=${group.id}" +
            "&isGroup=${group.isGroup}&page=0&pageSize=$limit&key=&read=false"
        val root = JSONObject(HiveHttp.get(context, path, "https://my.sjtu.edu.cn/ui/message/"))
        if (!root.optBoolean("success")) error(root.optString("message", "交我办返回失败"))
        val entities = root.optJSONArray("entities") ?: return emptyList()
        return (0 until entities.length()).mapNotNull { index ->
            val item = entities.optJSONObject(index) ?: return@mapNotNull null
            val id = item.text("messageId")
            if (id.isEmpty()) return@mapNotNull null
            PortalMessage(
                id = id,
                title = item.text("title")
                    .ifBlank { item.text("pushTitle") }
                    .ifBlank { group.name },
                body = item.text("pushContent")
                    .ifBlank { item.text("description") }
                    .ifBlank { messageContext(item) },
                source = item.optJSONObject("authClient")?.text("name")
                    .orEmpty()
                    .ifBlank { group.name },
                createdAt = item.text("createTime"),
                url = firstLink(item),
            )
        }
    }

    private fun firstLink(item: JSONObject): String? {
        val urls = item.optJSONArray("urlList") ?: return null
        for (index in 0 until urls.length()) {
            val candidate = urls.optJSONObject(index)?.text("url").orEmpty()
            if (candidate.startsWith("http")) return candidate
        }
        return null
    }

    private fun messageContext(item: JSONObject): String {
        val context = item.optJSONArray("context") ?: return ""
        val parts = mutableListOf<String>()
        for (index in 0 until context.length()) {
            val value = context.optJSONObject(index)?.text("value").orEmpty()
            if (value.isNotEmpty()) parts += value
        }
        return parts.joinToString(" · ")
    }
}
