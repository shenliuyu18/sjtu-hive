package com.sjtuhive.app.data

/**
 * 会话相关的纯逻辑（不依赖 Android），供 [HiveSession] / [CampusSession] / 云盘等复用，
 * 也方便在 JVM 单元测试里直接覆盖删除语义、成功判定与过期计算。
 */

/** 一条 Set-Cookie 的关键信息；[expiresAtMs] 为 Long.MAX_VALUE 表示会话 cookie（无过期时间）。 */
data class RawCookie(
    val name: String,
    val value: String,
    val expiresAtMs: Long = Long.MAX_VALUE,
    val domain: String = "",
    val path: String = "/",
    val secure: Boolean = false,
    val httpOnly: Boolean = false,
) {
    /** 空值或已过期 = 服务端要求删除这条 cookie。 */
    fun isDeletion(nowMs: Long): Boolean = value.isBlank() || expiresAtMs <= nowMs
}

/** jAccount 登录成功才下发的票据名；匿名访问只会拿到 JSESSIONID 之类。 */
const val JA_AUTH_COOKIE = "JAAuthCookie"

/** 存储里是否存在非空的 jAccount 票据。只查键存在会把空值/残票误判成已登录。 */
fun hasAuthTicket(store: Map<String, Map<String, String>>): Boolean =
    store.values.any { bucket ->
        bucket.entries.any { (name, value) ->
            name.equals(JA_AUTH_COOKIE, ignoreCase = true) && value.isNotBlank()
        }
    }

/**
 * 把一批 Set-Cookie 应用到某个域的桶上，带删除语义：
 * 空值或已过期的 cookie 从桶里移除，而不是像旧实现那样只合并永不删除，
 * 否则服务端已注销的票据会在本地永久残留、造成“假已登录”。
 * 返回是否发生了变化。
 */
fun applySetCookies(
    bucket: MutableMap<String, String>,
    cookies: List<RawCookie>,
    nowMs: Long,
): Boolean {
    var changed = false
    for (cookie in cookies) {
        if (cookie.name.isBlank()) continue
        if (cookie.isDeletion(nowMs)) {
            if (bucket.remove(cookie.name) != null) changed = true
        } else if (bucket[cookie.name] != cookie.value) {
            bucket[cookie.name] = cookie.value
            changed = true
        }
    }
    return changed
}

/**
 * 把 WebView 探测到的 cookie 头合并进桶。头里出现空值同样按删除处理；
 * 头里“没有”某条 cookie 不能证明它被删（可能只是路径不匹配），所以不做缺失删除。
 */
fun mergeCookieHeader(bucket: MutableMap<String, String>, header: Map<String, String>): Boolean {
    var changed = false
    for ((name, value) in header) {
        if (name.isBlank()) continue
        if (value.isBlank()) {
            if (bucket.remove(name) != null) changed = true
        } else if (bucket[name] != value) {
            bucket[name] = value
            changed = true
        }
    }
    return changed
}

/** 从整表里删掉所有域的 jAccount 票据（确认落到登录页时用），其余 cookie 保留。 */
fun removeAuthTicket(store: MutableMap<String, MutableMap<String, String>>): Boolean {
    var changed = false
    for (bucket in store.values) {
        val names = bucket.keys.filter { it.equals(JA_AUTH_COOKIE, ignoreCase = true) }
        for (name in names) {
            bucket.remove(name)
            changed = true
        }
    }
    return changed
}

/** 解析 URL 的 host 与 path（纯字符串处理，避免依赖 android.net.Uri）。 */
fun urlHostAndPath(url: String?): Pair<String, String> {
    val raw = url.orEmpty().trim()
    val afterScheme = raw.substringAfter("://", raw)
    val host = afterScheme.substringBefore('/').substringBefore('?')
        .substringAfter('@').substringBefore(':').lowercase()
    val path = "/" + afterScheme.substringAfter('/', "").substringBefore('?').substringBefore('#')
    return host to path.lowercase()
}

/**
 * 是否落到了登录页。jAccount 域本身（登录/二次验证页）与各站的 login 路径都算；
 * 注意 i.sjtu 的 /jaccountlogin 是 SSO 入口，停在那里同样说明没登录成功。
 */
fun isLoginUrl(url: String?): Boolean {
    if (url.isNullOrBlank()) return false
    val (host, path) = urlHostAndPath(url)
    if (host.startsWith("jaccount.")) return true
    val segments = path.split('/').filter { it.isNotEmpty() }
    return segments.any { segment ->
        segment == "login" || segment.startsWith("login.") ||
            segment.contains("jaccount") || segment == "saml" || segment == "cas"
    }
}

/**
 * 静默续期是否真的成功。旧实现只看目标域桶非空——匿名 JSESSIONID 也能让它为真，
 * 于是票据早已失效还报成功、界面死循环在“已登录但处处报错”。
 * 现在以最终落点为准：落到登录页必失败；落回目标域（或其子域）且桶里有 cookie 才算成功；
 * 落点未知（超时等）时，只有目标域 cookie 相对续期前发生了变化才算成功。
 */
fun refreshSucceeded(
    host: String,
    finalUrl: String?,
    before: Map<String, String>,
    after: Map<String, String>,
): Boolean {
    if (isLoginUrl(finalUrl)) return false
    if (after.isEmpty()) return false
    if (host.startsWith("jaccount.")) {
        return after.entries.any { (name, value) ->
            name.equals(JA_AUTH_COOKIE, ignoreCase = true) && value.isNotBlank()
        }
    }
    val (finalHost, _) = urlHostAndPath(finalUrl)
    if (finalHost.isNotEmpty()) {
        return finalHost == host || finalHost.endsWith(".$host") || host.endsWith(".$finalHost")
    }
    return after != before
}

/**
 * 由服务端 expiresIn（秒）算本地过期时刻，留安全余量但绝不人为拉长：
 * 旧实现 coerceAtLeast(3600) 把短命 token 硬撑到 1 小时，过期后还拿着死票发请求。
 * expiresIn 非正数视为已过期；很短的寿命按一半余量，避免刚拿到就判死。
 */
fun expiresAtFrom(nowMs: Long, expiresInSeconds: Long, safetyMarginSeconds: Long = 60): Long {
    if (expiresInSeconds <= 0) return nowMs
    val effective = when {
        expiresInSeconds <= safetyMarginSeconds * 2 -> expiresInSeconds / 2
        else -> expiresInSeconds - safetyMarginSeconds
    }.coerceAtLeast(1)
    return nowMs + effective * 1000
}

/**
 * Canvas 会话探活（GET /login/openid_connect 跟随重定向后）是否已建立：
 * 落回 oc 域且不在登录页才算成功。探活失败只说明 oc 会话过期，
 * jAccount 票据可能仍有效，调用方必须先静默续期再探一次，不能直接报未登录。
 */
fun canvasSessionProbeSucceeded(code: Int, finalUrl: String?): Boolean {
    if (code !in 200..299) return false
    val (finalHost, _) = urlHostAndPath(finalUrl)
    return finalHost == "oc.sjtu.edu.cn" && !isLoginUrl(finalUrl)
}

/** 只有 401 才代表登录失效；403 多半是权限/内容未开放，不能据此删登录态。 */
fun isAuthFailureCode(code: Int): Boolean = code == 401

/** OAuth state 校验：期望值与回跳值都必须非空且相等，空 state 不放行。 */
fun oauthStateValid(expected: String?, returned: String?): Boolean =
    !expected.isNullOrBlank() && !returned.isNullOrBlank() && expected == returned

/** cookie 元数据（属性 + 本地更新时刻），与值分开存，旧数据没有元数据也能读。 */
data class CookieMeta(
    val expiresAtMs: Long = Long.MAX_VALUE,
    val domain: String = "",
    val path: String = "/",
    val secure: Boolean = false,
    val httpOnly: Boolean = false,
    val updatedAtMs: Long = 0L,
) {
    fun isExpired(nowMs: Long): Boolean = expiresAtMs <= nowMs
}

/**
 * 决定要不要用落盘值覆盖 WebView 里的同名 cookie：
 * WebView 里没有 → 写；落盘值比上次从 WebView 收割之后更新（多半是 OkHttp 刚轮换的新票）→ 覆盖；
 * 否则 WebView 里的更新（比如用户刚在可见窗口完成登录），绝不能被旧 prefs 盖掉。
 */
fun shouldRestoreCookie(
    webViewValue: String?,
    storedValue: String,
    metaUpdatedAtMs: Long,
    harvestedAtMs: Long,
): Boolean {
    if (storedValue.isBlank()) return false
    if (webViewValue.isNullOrBlank()) return true
    if (webViewValue == storedValue) return false
    return metaUpdatedAtMs > harvestedAtMs
}
