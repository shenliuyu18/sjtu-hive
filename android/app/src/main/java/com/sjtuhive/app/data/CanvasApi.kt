package com.sjtuhive.app.data

import android.content.Context
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import okhttp3.OkHttpClient
import okhttp3.Request
import org.json.JSONArray
import org.json.JSONObject
import java.io.File

/** Canvas 未开放该课程内容（403/404），不等于登录失效。 */
class CanvasAccessException(message: String) : Exception(message)

/** 下载时落到登录页或收到 HTML，需要续期 Canvas 会话后重试。 */
private class CanvasDownloadAuthException(message: String) : Exception(message)

data class CanvasCourse(
    val id: Long,
    val name: String,
    val code: String,
    val term: String,
)

data class CanvasFile(
    val id: Long,
    val name: String,
    val size: Long,
    val contentType: String,
    val url: String,
    val updatedAt: String,
)

data class CanvasAssignment(
    val id: Long,
    val name: String,
    val dueAt: String,
    val points: Double,
    val url: String,
)

data class CanvasAnnouncement(
    val id: Long,
    val title: String,
    val postedAt: String,
    val url: String,
)

data class CanvasPage(
    val url: String,
    val title: String,
    val updatedAt: String,
)

data class CanvasDiscussion(
    val id: Long,
    val title: String,
    val postedAt: String,
    val replies: Int,
    val htmlUrl: String,
)

data class CanvasModuleItem(
    val id: Long,
    val title: String,
    val type: String,
    val url: String,
    val contentId: Long,
    val pageUrl: String,
)

data class CanvasModule(
    val id: Long,
    val name: String,
    val items: List<CanvasModuleItem>,
)

data class CanvasDoc(val title: String, val html: String)

/** Canvas（oc.sjtu.edu.cn）资料。账号使用用户在 Canvas 设置里生成的 API Token。 */
class CanvasApi(private val context: Context) {

    private val prefs = context.getSharedPreferences("hive_canvas", Context.MODE_PRIVATE)

    fun token(): String = SecureStore.decryptPref(context, prefs.getString("token", "").orEmpty())

    fun usable(): Boolean {
        if (token().isNotEmpty()) return true
        return hasAuthTicket(HiveSession.store(context))
    }

    private var sessionReadyAt = 0L

    private suspend fun ensureSession() {
        // 会话就绪标记带 TTL 定期复检，旧实现一旦为 true 永不复检，
        // 服务端会话过期后还一直以为就绪、靠接口 401 兜底。
        if (System.currentTimeMillis() - sessionReadyAt < SESSION_TTL_MS) return
        if (probeSession()) {
            sessionReadyAt = System.currentTimeMillis()
            return
        }
        // oc 会话过期不等于 jAccount 未登录：票据还在时先静默走一次 SSO 换新会话再探活，
        // 只有续期后仍落登录页才报未登录。旧实现探活只看状态码、靠接口 401 触发续期；
        // 加了落点判定后若直接抛错，就会把“可静默续期”误报成“请先登录”。
        sessionReadyAt = 0L
        if (hasAuthTicket(HiveSession.store(context))) {
            runCatching { CampusSession.refresh(context, "oc.sjtu.edu.cn") }
            if (probeSession()) {
                sessionReadyAt = System.currentTimeMillis()
                return
            }
        }
        throw CampusAuthException("请先在设置中登录 jAccount")
    }

    private suspend fun probeSession(): Boolean {
        val result = HiveHttp.raw(
            context,
            "https://oc.sjtu.edu.cn/login/openid_connect",
            "https://oc.sjtu.edu.cn/",
        )
        // 跟随重定向后落到登录页也会返回 200，必须看最终落点，不能只看状态码。
        return canvasSessionProbeSucceeded(result.code, result.url)
    }

    fun saveToken(value: String) {
        prefs.edit()
            .putString("token", SecureStore.encryptPref(context, value.trim()))
            .commit()
    }

    fun clearToken() {
        prefs.edit().remove("token").commit()
    }

    /** 冷启动先读磁盘快照，随后页面会刷新覆盖。 */
    fun coursesCached(): List<CanvasCourse> =
        HiveCache.getString(context, "canvas:courses")?.let { body ->
            runCatching { parseCourses(body) }.getOrNull()
        } ?: emptyList()

    fun filesCached(courseId: Long): List<CanvasFile> =
        HiveCache.getString(context, "canvas:files:$courseId")?.let { body ->
            runCatching { parseFiles(body) }.getOrNull()
        } ?: emptyList()

    suspend fun courses(): List<CanvasCourse> = withContext(Dispatchers.IO) {
        val body = getList("/courses?enrollment_state=active&per_page=100&include[]=term")
        HiveCache.putString(context, "canvas:courses", body)
        parseCourses(body)
    }

    private fun parseCourses(body: String): List<CanvasCourse> {
        val array = JSONArray(body)
        val result = mutableListOf<CanvasCourse>()
        for (index in 0 until array.length()) {
            val item = array.optJSONObject(index) ?: continue
            val name = item.text("name")
            if (name.isEmpty()) continue
            result += CanvasCourse(
                id = item.optLong("id"),
                name = name,
                code = item.text("course_code"),
                term = item.optJSONObject("term")?.text("name").orEmpty(),
            )
        }
        return result.sortedBy { it.name }
    }

    suspend fun files(courseId: Long): List<CanvasFile> = withContext(Dispatchers.IO) {
        val body = getList("/courses/$courseId/files?per_page=100&sort=name&order=asc")
        HiveCache.putString(context, "canvas:files:$courseId", body)
        parseFiles(body)
    }

    private fun parseFiles(body: String): List<CanvasFile> {
        val array = JSONArray(body)
        val result = mutableListOf<CanvasFile>()
        for (index in 0 until array.length()) {
            val item = array.optJSONObject(index) ?: continue
            val name = item.text("display_name").ifBlank { item.text("filename") }
            val url = item.text("url")
            if (name.isEmpty() || url.isEmpty()) continue
            result += CanvasFile(
                id = item.optLong("id"),
                name = name,
                size = item.optLong("size"),
                contentType = item.text("content-type").ifBlank { item.text("content_type") },
                url = url,
                updatedAt = item.text("updated_at").ifBlank { item.text("created_at") },
            )
        }
        return result
    }

    suspend fun file(fileId: Long): CanvasFile = withContext(Dispatchers.IO) {
        val item = JSONObject(get("/files/$fileId"))
        CanvasFile(
            id = item.optLong("id", fileId),
            name = item.text("display_name").ifBlank { item.text("filename") },
            size = item.optLong("size"),
            contentType = item.text("content-type").ifBlank { item.text("content_type") },
            url = item.text("url"),
            updatedAt = item.text("updated_at").ifBlank { item.text("created_at") },
        )
    }

    suspend fun download(file: CanvasFile, cacheDir: File): File = withContext(Dispatchers.IO) {
        if (token().isEmpty()) ensureSession()
        val name = file.name.replace(Regex("[\\\\/:*?\"<>|]"), "_").ifBlank { "canvas-file" }
        val directory = File(cacheDir, "canvas-preview").apply { mkdirs() }
        // 缓存名带上文件 ID：不同课程常有同名文件，按纯文件名会互相覆盖并导致反复重下。
        val target = File(directory, "${file.id}-$name")
        // 大小一致才复用，避免上次中断留下的半截文件被当成完整缓存；
        // 旧版本可能把登录页 HTML 当成文件写进缓存，这里一并识别并清掉重下。
        if (target.exists() && target.length() > 0 &&
            (file.size <= 0 || target.length() == file.size) && looksLikeFile(target, name)
        ) {
            return@withContext target
        }
        target.delete()
        // 批量导出中途会话过期时先静默续期再重试当前文件，避免后半段全部掉登录。
        for (attempt in 0..1) {
            try {
                return@withContext downloadOnce(file, name, directory, target)
            } catch (error: CanvasDownloadAuthException) {
                if (attempt > 0 || token().isNotEmpty()) {
                    throw CampusAuthException("Canvas 登录已失效，请重新登录后再试")
                }
                sessionReadyAt = 0L
                runCatching { CampusSession.refresh(context, "oc.sjtu.edu.cn") }
                ensureSession()
            }
        }
        throw CampusAuthException("Canvas 登录已失效，请重新登录后再试")
    }

    private suspend fun downloadOnce(file: CanvasFile, name: String, directory: File, target: File): File {
        val token = token()
        val builder = Request.Builder().url(file.url)
        if (token.isNotEmpty()) builder.header("Authorization", "Bearer $token")
        val httpClient = if (token.isEmpty()) HiveHttp.client(context) else downloadClient
        httpClient.newCall(builder.build()).execute().use { response ->
            if (response.code == 401 || response.code == 403) {
                throw CanvasDownloadAuthException("Canvas 登录已失效，请重新登录后再试")
            }
            if (!response.isSuccessful) error("下载失败：HTTP ${response.code}")
            val finalUrl = response.request.url.toString()
            if (looksLikeLoginUrl(finalUrl)) {
                throw CanvasDownloadAuthException("Canvas 登录已失效，请重新登录后再试")
            }
            val contentType = response.header("Content-Type")?.lowercase().orEmpty()
            val body = response.body ?: error("下载失败：响应为空")
            val temp = File(directory, "${file.id}-$name.part")
            temp.outputStream().use { output -> body.byteStream().use { it.copyTo(output) } }
            if (file.size > 0 && temp.length() != file.size) {
                temp.delete()
                error("下载不完整（${temp.length() / 1024}KB / ${file.size / 1024}KB），请重试")
            }
            if (contentType.startsWith("text/html")) {
                temp.delete()
                throw CanvasDownloadAuthException("Canvas 返回了网页而不是文件，登录可能已失效，请重新登录后再试")
            }
            if (contentType.startsWith("application/json") && !name.endsWith(".json", true)) {
                temp.delete()
                error("Canvas 返回了网页而不是文件，请稍后重试")
            }
            if (!looksLikeFile(temp, name)) {
                val html = looksLikeHtml(temp)
                temp.delete()
                if (html) {
                    throw CanvasDownloadAuthException("Canvas 返回了网页而不是文件，登录可能已失效，请重新登录后再试")
                }
                error("下载到的文件已损坏，请稍后重试")
            }
            if (!temp.renameTo(target)) {
                temp.copyTo(target, overwrite = true)
                temp.delete()
            }
        }
        return target
    }

    private fun looksLikeHtml(file: File): Boolean {
        val head = ByteArray(32)
        val read = try {
            file.inputStream().use { it.read(head) }
        } catch (_: Exception) {
            return false
        }
        if (read <= 0) return false
        val text = String(head, 0, read, Charsets.ISO_8859_1).trimStart().lowercase()
        return text.startsWith("<!doctype") || text.startsWith("<html")
    }

    private fun looksLikeLoginUrl(url: String): Boolean {
        val path = url.substringAfter("://", url).substringAfter('/', "").substringBefore('?').lowercase()
        return path == "login" || path.startsWith("login/") || path.contains("jaccount") || path.contains("/saml")
    }

    /** 校验文件头，防止登录页 HTML 被当成 PDF/Office 文档缓存。 */
    private fun looksLikeFile(file: File, name: String): Boolean {
        val head = ByteArray(16)
        val read = try {
            file.inputStream().use { it.read(head) }
        } catch (_: Exception) {
            return false
        }
        if (read <= 0) return false
        val text = String(head, 0, read, Charsets.ISO_8859_1).trimStart().lowercase()
        if (text.startsWith("<!doctype") || text.startsWith("<html")) return false
        val ext = name.substringAfterLast('.', "").lowercase()
        return when (ext) {
            "pdf" -> read >= 5 && String(head, 0, 5, Charsets.ISO_8859_1) == "%PDF-"
            "docx", "xlsx", "pptx", "zip" -> read >= 2 && head[0] == 'P'.code.toByte() && head[1] == 'K'.code.toByte()
            "jpg", "jpeg" -> read >= 2 && head[0] == 0xFF.toByte() && head[1] == 0xD8.toByte()
            "png" -> read >= 4 && head[0] == 0x89.toByte() && head[1] == 'P'.code.toByte() &&
                head[2] == 'N'.code.toByte() && head[3] == 'G'.code.toByte()
            else -> true
        }
    }

    suspend fun assignments(courseId: Long): List<CanvasAssignment> = withContext(Dispatchers.IO) {
        val array = JSONArray(getList("/courses/$courseId/assignments?per_page=100&order_by=due_at"))
        (0 until array.length()).mapNotNull { index ->
            val item = array.optJSONObject(index) ?: return@mapNotNull null
            val name = item.text("name")
            if (name.isEmpty()) return@mapNotNull null
            CanvasAssignment(
                id = item.optLong("id"),
                name = name,
                dueAt = item.text("due_at"),
                points = item.optDouble("points_possible", 0.0),
                url = item.text("html_url"),
            )
        }
    }

    suspend fun announcements(courseId: Long): List<CanvasAnnouncement> = withContext(Dispatchers.IO) {
        val array = JSONArray(
            getList("/courses/$courseId/discussion_topics?only_announcements=true&per_page=50"),
        )
        (0 until array.length()).mapNotNull { index ->
            val item = array.optJSONObject(index) ?: return@mapNotNull null
            val title = item.text("title")
            if (title.isEmpty()) return@mapNotNull null
            CanvasAnnouncement(
                id = item.optLong("id"),
                title = title,
                postedAt = item.text("posted_at").ifBlank { item.text("created_at") },
                url = item.text("html_url"),
            )
        }
    }

    /** 课程页面（Pages）：列表与正文。 */
    suspend fun pages(courseId: Long): List<CanvasPage> = withContext(Dispatchers.IO) {
        val array = JSONArray(getList("/courses/$courseId/pages?per_page=100&sort=title"))
        (0 until array.length()).mapNotNull { index ->
            val item = array.optJSONObject(index) ?: return@mapNotNull null
            val url = item.text("url")
            if (url.isEmpty()) return@mapNotNull null
            CanvasPage(
                url = url,
                title = item.text("title").ifBlank { url },
                updatedAt = item.text("updated_at"),
            )
        }
    }

    suspend fun pageBody(courseId: Long, pageUrl: String): CanvasDoc = withContext(Dispatchers.IO) {
        val item = JSONObject(get("/courses/$courseId/pages/$pageUrl"))
        CanvasDoc(title = item.text("title"), html = item.text("body"))
    }

    /** 课程讨论（Discussion Topics）：列表与正文。 */
    suspend fun discussions(courseId: Long): List<CanvasDiscussion> = withContext(Dispatchers.IO) {
        val array = JSONArray(getList("/courses/$courseId/discussion_topics?per_page=100"))
        (0 until array.length()).mapNotNull { index ->
            val item = array.optJSONObject(index) ?: return@mapNotNull null
            val title = item.text("title")
            if (title.isEmpty()) return@mapNotNull null
            CanvasDiscussion(
                id = item.optLong("id"),
                title = title,
                postedAt = item.text("posted_at").ifBlank { item.text("created_at") },
                replies = item.optInt("discussion_subentry_count"),
                htmlUrl = item.text("html_url"),
            )
        }
    }

    suspend fun discussionBody(courseId: Long, id: Long): CanvasDoc = withContext(Dispatchers.IO) {
        val item = JSONObject(get("/courses/$courseId/discussion_topics/$id"))
        CanvasDoc(title = item.text("title"), html = item.text("message"))
    }

    suspend fun modules(courseId: Long): List<CanvasModule> = withContext(Dispatchers.IO) {
        val array = JSONArray(getList("/courses/$courseId/modules?include[]=items&per_page=100"))
        (0 until array.length()).mapNotNull { index ->
            val item = array.optJSONObject(index) ?: return@mapNotNull null
            val name = item.text("name")
            if (name.isEmpty()) return@mapNotNull null
            val items = mutableListOf<CanvasModuleItem>()
            item.optJSONArray("items")?.let { list ->
                for (itemIndex in 0 until list.length()) {
                    val child = list.optJSONObject(itemIndex) ?: continue
                    val title = child.text("title")
                    if (title.isEmpty()) continue
                    items += CanvasModuleItem(
                        id = child.optLong("id"),
                        title = title,
                        type = child.text("type"),
                        url = child.text("html_url").ifBlank { child.text("url") },
                        contentId = child.optLong("content_id"),
                        pageUrl = child.text("page_url"),
                    )
                }
            }
            CanvasModule(
                id = item.optLong("id"),
                name = name,
                items = items,
            )
        }
    }

    suspend fun page(courseId: Long, pageUrl: String): CanvasDoc = withContext(Dispatchers.IO) {
        val root = JSONObject(get("/courses/$courseId/pages/$pageUrl"))
        CanvasDoc(root.text("title"), root.text("body"))
    }

    suspend fun assignmentDoc(courseId: Long, assignmentId: Long): CanvasDoc =
        withContext(Dispatchers.IO) {
            val root = JSONObject(get("/courses/$courseId/assignments/$assignmentId"))
            CanvasDoc(root.text("name"), root.text("description"))
        }

    suspend fun discussionDoc(courseId: Long, topicId: Long): CanvasDoc =
        withContext(Dispatchers.IO) {
            val root = JSONObject(get("/courses/$courseId/discussion_topics/$topicId"))
            CanvasDoc(root.text("title"), root.text("message"))
        }

    private suspend fun get(path: String): String {
        val token = token()
        if (token.isEmpty()) ensureSession()
        val current = token()
        val result = HiveHttp.raw(
            context,
            "$BASE$path",
            "https://oc.sjtu.edu.cn/",
            headers = if (current.isEmpty()) emptyMap() else mapOf("Authorization" to "Bearer $current"),
        )
        if (result.code == 404) throw CanvasAccessException("Canvas 资源不存在或无访问权限")
        if (result.code == 401 || result.code == 403) {
            // 用 API Token 时 401/403 是 token/权限问题，刷 jAccount 会话没有意义。
            if (current.isNotEmpty()) {
                if (result.code == 403) {
                    throw CanvasAccessException("没有访问权限（课程可能未开放该内容）")
                }
                throw CampusAuthException("Canvas Token 已失效，请在设置中更新")
            }
            // Canvas 会话过期但 jAccount 仍有效时，静默走一次 SSO 换新会话再试一次；
            // 只有重试仍然失败才报登录失效，避免「无内容/会话过期」被误报成未登录。
            sessionReadyAt = 0L
            runCatching { CampusSession.refresh(context, "oc.sjtu.edu.cn") }
            // 以探活结果为准：续期的落点判定可能假阴性，探活通过就该重试。
            val sessionOk = runCatching { ensureSession() }.isSuccess
            val fresh = token()
            if (sessionOk || fresh.isNotEmpty()) {
                val retry = HiveHttp.raw(
                    context,
                    "$BASE$path",
                    "https://oc.sjtu.edu.cn/",
                    headers = if (fresh.isEmpty()) emptyMap() else mapOf("Authorization" to "Bearer $fresh"),
                )
                if (retry.code in 200..299) return retry.body
                if (retry.code == 403 || retry.code == 404) {
                    throw CanvasAccessException("没有访问权限（课程可能未开放该内容）")
                }
            }
            if (result.code == 403) throw CanvasAccessException("没有访问权限（课程可能未开放该内容）")
            throw CampusAuthException("Canvas 登录已失效，请先在设置中重新登录 jAccount")
        }
        if (result.code !in 200..299) error("Canvas 返回 HTTP ${result.code}")
        return result.body
    }

    /** 课程未开放某类内容时 Canvas 返回 403/404，按空列表处理而不是报登录失效。 */
    private suspend fun getList(path: String): String = try {
        get(path)
    } catch (_: CanvasAccessException) {
        "[]"
    }

    companion object {
        private const val SESSION_TTL_MS = 10 * 60 * 1000L
        private const val BASE = "https://oc.sjtu.edu.cn/api/v1"
        private val downloadClient = OkHttpClient.Builder().followRedirects(true).build()
    }
}
