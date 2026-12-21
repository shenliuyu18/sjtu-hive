package com.sjtuhive.app.data

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class SessionLogicTest {

    @Test
    fun `auth ticket requires non-blank value`() {
        assertFalse(hasAuthTicket(emptyMap()))
        assertFalse(hasAuthTicket(mapOf("jaccount.sjtu.edu.cn" to mapOf("JAAuthCookie" to ""))))
        assertFalse(hasAuthTicket(mapOf("my.sjtu.edu.cn" to mapOf("JSESSIONID" to "abc"))))
        assertTrue(hasAuthTicket(mapOf("my.sjtu.edu.cn" to mapOf("JAAuthCookie" to "ticket"))))
        assertTrue(hasAuthTicket(mapOf("x" to mapOf("jaauthcookie" to "ticket"))))
    }

    @Test
    fun `set-cookie deletion semantics remove empty and expired`() {
        val bucket = mutableMapOf("a" to "1", "b" to "2", "c" to "3")
        val changed = applySetCookies(
            bucket,
            listOf(
                RawCookie("a", ""),
                RawCookie("b", "2", expiresAtMs = 100),
                RawCookie("c", "new"),
                RawCookie("d", "4"),
            ),
            nowMs = 200,
        )
        assertTrue(changed)
        assertEquals(mapOf("c" to "new", "d" to "4"), bucket)
    }

    @Test
    fun `merge cookie header deletes empty but keeps missing`() {
        val bucket = mutableMapOf("keep" to "1", "gone" to "2")
        mergeCookieHeader(bucket, mapOf("gone" to "", "fresh" to "3"))
        assertEquals(mapOf("keep" to "1", "fresh" to "3"), bucket)
    }

    @Test
    fun `remove auth ticket only removes ticket`() {
        val store = mutableMapOf(
            "jaccount.sjtu.edu.cn" to mutableMapOf("JAAuthCookie" to "t", "JSESSIONID" to "s"),
            "my.sjtu.edu.cn" to mutableMapOf("JAAuthCookie" to "t2"),
        )
        assertTrue(removeAuthTicket(store))
        assertEquals(mapOf("JSESSIONID" to "s"), store["jaccount.sjtu.edu.cn"])
        assertTrue(store["my.sjtu.edu.cn"].orEmpty().isEmpty())
        assertFalse(hasAuthTicket(store))
    }

    @Test
    fun `login url detection`() {
        assertTrue(isLoginUrl("https://jaccount.sjtu.edu.cn/jaccount/jalogin?x=1"))
        assertTrue(isLoginUrl("https://oc.sjtu.edu.cn/login/openid_connect"))
        assertTrue(isLoginUrl("https://i.sjtu.edu.cn/jaccountlogin"))
        assertFalse(isLoginUrl("https://my.sjtu.edu.cn/ui/message/"))
        assertFalse(isLoginUrl("https://v.sjtu.edu.cn/jy-application-resourcemanage-ui/"))
        assertFalse(isLoginUrl(null))
        assertFalse(isLoginUrl(""))
    }

    @Test
    fun `refresh success requires landing on target not login page`() {
        val before = mapOf("JSESSIONID" to "old")
        val anon = mapOf("JSESSIONID" to "anon")
        // 落到登录页：哪怕桶里有匿名 cookie 也算失败（旧实现会误判成功）。
        assertFalse(
            refreshSucceeded(
                "my.sjtu.edu.cn",
                "https://jaccount.sjtu.edu.cn/jaccount/",
                before,
                anon,
            ),
        )
        // 落回目标域且有 cookie：成功（值没变也算，会话本来就有效）。
        assertTrue(
            refreshSucceeded("my.sjtu.edu.cn", "https://my.sjtu.edu.cn/ui/", before, before),
        )
        // 落点未知且 cookie 没变化：保守判失败。
        assertFalse(refreshSucceeded("my.sjtu.edu.cn", null, before, before))
        // 落点未知但 cookie 已轮换：成功。
        assertTrue(refreshSucceeded("my.sjtu.edu.cn", null, before, anon))
        // 桶为空：失败。
        assertFalse(
            refreshSucceeded("my.sjtu.edu.cn", "https://my.sjtu.edu.cn/", before, emptyMap()),
        )
        // jAccount 本身要求非空票据。
        assertFalse(
            refreshSucceeded(
                "jaccount.sjtu.edu.cn",
                "https://jaccount.sjtu.edu.cn/jaccount/",
                before,
                anon,
            ),
        )
    }

    @Test
    fun `expiry is never artificially extended`() {
        val now = 1_000_000L
        // 短命 token 不再被硬撑到 1 小时。
        assertEquals(now + 240_000, expiresAtFrom(now, 300))
        assertEquals(now + 15_000, expiresAtFrom(now, 30))
        assertEquals(now, expiresAtFrom(now, 0))
        assertEquals(now, expiresAtFrom(now, -10))
        assertEquals(now + (3600 - 60) * 1000, expiresAtFrom(now, 3600))
    }

    @Test
    fun `only 401 is auth failure`() {
        assertTrue(isAuthFailureCode(401))
        assertFalse(isAuthFailureCode(403))
        assertFalse(isAuthFailureCode(200))
    }

    @Test
    fun `oauth state must be non-blank and equal`() {
        assertTrue(oauthStateValid("abc", "abc"))
        assertFalse(oauthStateValid("abc", ""))
        assertFalse(oauthStateValid("abc", null))
        assertFalse(oauthStateValid("", ""))
        assertFalse(oauthStateValid("abc", "xyz"))
    }

    @Test
    fun `restore does not overwrite newer webview login`() {
        // WebView 缺失：补写。
        assertTrue(shouldRestoreCookie(null, "stored", metaUpdatedAtMs = 0, harvestedAtMs = 100))
        // 值相同：不写。
        assertFalse(shouldRestoreCookie("same", "same", metaUpdatedAtMs = 200, harvestedAtMs = 100))
        // 落盘值是收割之后更新的（OkHttp 轮换）：覆盖 WebView 里的旧值。
        assertTrue(shouldRestoreCookie("old", "new", metaUpdatedAtMs = 200, harvestedAtMs = 100))
        // 落盘值不比收割新：WebView 里的是刚完成的新登录，绝不覆盖。
        assertFalse(shouldRestoreCookie("fresh", "stale", metaUpdatedAtMs = 50, harvestedAtMs = 100))
        assertFalse(shouldRestoreCookie("fresh", "stale", metaUpdatedAtMs = 0, harvestedAtMs = 0))
        // 落盘空值永不写。
        assertFalse(shouldRestoreCookie(null, "", metaUpdatedAtMs = 200, harvestedAtMs = 100))
    }

    @Test
    fun `canvas probe requires landing back on oc outside login pages`() {
        // SSO 成功落回 Canvas 首页/课程页。
        assertTrue(canvasSessionProbeSucceeded(200, "https://oc.sjtu.edu.cn/"))
        assertTrue(canvasSessionProbeSucceeded(200, "https://oc.sjtu.edu.cn/courses"))
        // oc 会话过期：重定向链停在 jAccount 登录页或 oc 登录入口，状态码仍是 200。
        assertFalse(
            canvasSessionProbeSucceeded(
                200,
                "https://jaccount.sjtu.edu.cn/jaccount/jalogin?sid=canvas",
            ),
        )
        assertFalse(canvasSessionProbeSucceeded(200, "https://oc.sjtu.edu.cn/login/openid_connect"))
        assertFalse(canvasSessionProbeSucceeded(200, "https://oc.sjtu.edu.cn/login/canvas"))
        // 非 2xx / 落点未知一律不算就绪。
        assertFalse(canvasSessionProbeSucceeded(401, "https://oc.sjtu.edu.cn/"))
        assertFalse(canvasSessionProbeSucceeded(200, null))
        assertFalse(canvasSessionProbeSucceeded(200, ""))
    }

    @Test
    fun `legacy store ticket in any host bucket counts as logged in`() {
        // 旧版明文存储：JAAuthCookie 可能只收割进 my 桶（jaccount 桶只有 JSESSIONID），
        // usable/isLoggedIn 不能只查 jaccount 桶，否则覆盖安装后误判未登录。
        val legacy = mapOf(
            "my.sjtu.edu.cn" to mapOf("JAAuthCookie" to "ticket", "JSESSIONID" to "a"),
            "jaccount.sjtu.edu.cn" to mapOf("JSESSIONID" to "b"),
            "oc.sjtu.edu.cn" to mapOf("_legacy_normandy_session" to "c"),
        )
        assertTrue(hasAuthTicket(legacy))
    }
}
