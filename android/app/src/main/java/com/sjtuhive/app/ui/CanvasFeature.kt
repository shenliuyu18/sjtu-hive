package com.sjtuhive.app.ui

import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.text.TextUtils
import android.webkit.WebView
import android.widget.Toast
import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.toArgb
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import com.sjtuhive.app.data.CanvasAnnouncement
import com.sjtuhive.app.data.CanvasApi
import com.sjtuhive.app.data.CanvasAssignment
import com.sjtuhive.app.data.CampusAuthException
import com.sjtuhive.app.data.CanvasCourse
import com.sjtuhive.app.data.CanvasDoc
import com.sjtuhive.app.data.CanvasFile
import com.sjtuhive.app.data.CanvasModule
import kotlinx.coroutines.launch

private fun toast(context: Context, message: String) {
    Toast.makeText(context, message, Toast.LENGTH_SHORT).show()
}

private fun formatBytes(bytes: Long): String = when {
    bytes <= 0 -> ""
    bytes < 1024 -> "$bytes B"
    bytes < 1024 * 1024 -> "%.1f KB".format(bytes / 1024.0)
    bytes < 1024L * 1024 * 1024 -> "%.1f MB".format(bytes / 1024.0 / 1024.0)
    else -> "%.1f GB".format(bytes / 1024.0 / 1024.0 / 1024.0)
}

private fun formatDue(value: String): String = value.replace("T", " ").take(16)

private fun moduleTypeLabel(type: String): String = when (type) {
    "Page" -> "页面"
    "File" -> "文件"
    "Assignment" -> "作业"
    "Discussion" -> "讨论"
    "Quiz" -> "测验"
    "SubHeader" -> "小节"
    "ExternalUrl" -> "链接"
    "ExternalTool" -> "工具"
    else -> type
}

private fun formatPoints(points: Double): String =
    if (points % 1.0 == 0.0) "%.0f".format(points) else "%.1f".format(points)

private fun openLink(context: Context, url: String) {
    if (url.isBlank()) {
        toast(context, "没有可打开的链接")
        return
    }
    runCatching {
        context.startActivity(
            Intent(Intent.ACTION_VIEW, Uri.parse(url)).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
        )
    }.onFailure { toast(context, "没有可打开该链接的应用") }
}

@Composable
fun CanvasScreen(
    context: Context,
    onClose: () -> Unit,
    initialCourseId: Long? = null,
) {
    val api = remember { CanvasApi(context) }
    var configured by remember { mutableStateOf(api.usable()) }
    var tokenInput by remember { mutableStateOf("") }
    var courses by remember { mutableStateOf<List<CanvasCourse>>(emptyList()) }
    var course by remember { mutableStateOf<CanvasCourse?>(null) }
    var files by remember { mutableStateOf<List<CanvasFile>>(emptyList()) }
    var assignments by remember { mutableStateOf<List<CanvasAssignment>>(emptyList()) }
    var announcements by remember { mutableStateOf<List<CanvasAnnouncement>>(emptyList()) }
    var modules by remember { mutableStateOf<List<CanvasModule>>(emptyList()) }
    var section by remember { mutableStateOf("files") }
    var loading by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<String?>(null) }
    var reload by remember { mutableIntStateOf(0) }
    var showTokenDialog by remember { mutableStateOf(false) }
    var pages by remember { mutableStateOf<List<com.sjtuhive.app.data.CanvasPage>>(emptyList()) }
    var discussions by remember { mutableStateOf<List<com.sjtuhive.app.data.CanvasDiscussion>>(emptyList()) }
    var exporting by remember { mutableStateOf(false) }
    var reading by remember { mutableStateOf<CanvasDoc?>(null) }
    var opening by remember { mutableStateOf(false) }
    var courseQuery by remember { mutableStateOf("") }
    var showArchived by remember { mutableStateOf(false) }
    val archivePrefs = remember {
        context.getSharedPreferences("hive_canvas_archive", Context.MODE_PRIVATE)
    }
    var archivedIds by remember {
        mutableStateOf(archivePrefs.getStringSet("ids", emptySet()).orEmpty())
    }

    fun toggleArchive(id: Long) {
        val key = id.toString()
        val next = if (key in archivedIds) archivedIds - key else archivedIds + key
        archivedIds = next
        archivePrefs.edit().putStringSet("ids", next).apply()
    }
    val scope = rememberCoroutineScope()

    // 深链：链接指向某门 Canvas 课程时，列表就绪后直接进入该课程
    LaunchedEffect(initialCourseId, courses) {
        val target = initialCourseId ?: return@LaunchedEffect
        if (course != null) return@LaunchedEffect
        courses.firstOrNull { it.id == target }?.let { course = it }
    }

    LaunchedEffect(configured, course?.id, section, reload) {
        if (!configured) return@LaunchedEffect
        loading = true
        error = null
        val current = course
        runCatching {
            if (current == null) {
                // 冷启动先用磁盘快照，再刷新覆盖
                if (courses.isEmpty()) {
                    runCatching { courses = api.coursesCached() }
                }
                courses = api.courses()
                files = emptyList()
                assignments = emptyList()
                announcements = emptyList()
                modules = emptyList()
            } else {
                when (section) {
                    "modules" -> modules = api.modules(current.id)
                    "assignments" -> assignments = api.assignments(current.id)
                    "announcements" -> announcements = api.announcements(current.id)
                    "pages" -> pages = api.pages(current.id)
                    "discussions" -> discussions = api.discussions(current.id)
                    else -> {
                        if (files.isEmpty()) {
                            runCatching { files = api.filesCached(current.id) }
                        }
                        files = api.files(current.id)
                    }
                }
            }
        }.onFailure {
            error = it.message ?: "Canvas 读取失败"
            if (it.message?.contains("Token") == true || it.message?.contains("jAccount") == true) {
                configured = api.usable()
            }
        }
        loading = false
    }

    BackHandler {
        when {
            reading != null -> reading = null
            course != null -> course = null
            else -> onClose()
        }
    }

    fun openDoc(fallbackUrl: String, loader: suspend () -> CanvasDoc) {
        scope.launch {
            opening = true
            val doc = runCatching { loader() }.getOrNull()
            if (doc != null && doc.html.isNotBlank()) {
                reading = doc
            } else if (fallbackUrl.isNotBlank()) {
                openLink(context, fallbackUrl)
            } else {
                toast(context, "这条内容没有可显示的正文")
            }
            opening = false
        }
    }

    Column(
        Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background),
    ) {
        Row(
            Modifier
                .fillMaxWidth()
                .padding(start = 8.dp, end = 12.dp, top = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            TextButton(onClick = { if (course != null) course = null else onClose() }) {
                Text("← 返回")
            }
            Column(Modifier.weight(1f)) {
                Text(
                    course?.name ?: "Canvas 资料",
                    style = MaterialTheme.typography.titleLarge,
                    maxLines = 1,
                )
                Text(
                    when {
                        !configured -> "需要访问令牌"
                        loading -> "正在读取…"
                        error != null -> error ?: ""
                        course == null -> "${courses.size} 门课程"
                        section == "modules" -> "${modules.size} 个模块"
                        section == "assignments" -> "${assignments.size} 个作业"
                        section == "announcements" -> "${announcements.size} 条公告"
                        section == "pages" -> "${pages.size} 个页面"
                        section == "discussions" -> "${discussions.size} 个讨论"
                        else -> "${files.size} 个文件"
                    },
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (configured) {
                TextButton(onClick = { showTokenDialog = true }) { Text("Token") }
            }
        }

        if (!configured) {
            Column(
                Modifier.padding(24.dp),
                verticalArrangement = Arrangement.spacedBy(14.dp),
            ) {
                Text("配置 Canvas", style = MaterialTheme.typography.titleMedium)
                Text(
                    "Canvas 会优先复用“设置 → 校园登录”的 jAccount。请先在设置中登录一次；如果自动登录不可用，也可以粘贴 Canvas 访问令牌。",
                    style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = tokenInput,
                    onValueChange = { tokenInput = it },
                    label = { Text("Canvas Token") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                Button(
                    onClick = {
                        if (tokenInput.isBlank()) {
                            toast(context, "请粘贴 Token")
                            return@Button
                        }
                        val saved = runCatching { api.saveToken(tokenInput) }
                        if (saved.isFailure) {
                            toast(context, saved.exceptionOrNull()?.message ?: "保存失败")
                            return@Button
                        }
                        configured = true
                        reload++
                    },
                ) { Text("保存并读取") }
            }
        } else if (loading && courses.isEmpty() && files.isEmpty()) {
            Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                CircularProgressIndicator()
            }
        } else {
            if (course != null) {
                Row(
                    Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 16.dp),
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    listOf(
                        "files" to "文件",
                        "modules" to "模块",
                        "assignments" to "作业",
                        "pages" to "页面",
                        "discussions" to "讨论",
                        "announcements" to "公告",
                    ).forEach { (key, label) ->
                        FilterChip(
                            selected = section == key,
                            onClick = { section = key },
                            label = { Text(label) },
                        )
                    }
                }
            }
            if (course == null) {
                Row(
                    Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 16.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    OutlinedTextField(
                        value = courseQuery,
                        onValueChange = { courseQuery = it },
                        placeholder = { Text("搜索课程名或代码") },
                        singleLine = true,
                        modifier = Modifier.weight(1f),
                    )
                    FilterChip(
                        selected = showArchived,
                        onClick = { showArchived = !showArchived },
                        label = { Text(if (showArchived) "归档" else "进行中") },
                    )
                }
            }
            LazyColumn(
                contentPadding = PaddingValues(start = 16.dp, end = 16.dp, top = 8.dp, bottom = 40.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                if (error != null) {
                    item {
                        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                            Text(
                                "读取失败：$error",
                                style = MaterialTheme.typography.bodyMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                            TextButton(onClick = { reload++ }) { Text("重试") }
                        }
                    }
                }
                if (course == null) {
                    val lower = courseQuery.trim().lowercase()
                    val filtered = courses.filter { item ->
                        (item.id.toString() in archivedIds) == showArchived &&
                            (
                                lower.isEmpty() ||
                                    item.name.lowercase().contains(lower) ||
                                    item.code.lowercase().contains(lower)
                                )
                    }
                    val groups = filtered.groupBy { it.term.ifBlank { "其他" } }
                    groups.forEach { (term, termCourses) ->
                        item(key = "term-$term") {
                            Text(
                                term,
                                style = MaterialTheme.typography.labelLarge,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.padding(top = 6.dp),
                            )
                        }
                        items(termCourses, key = { it.id }) { item ->
                            Row(
                                Modifier
                                    .fillMaxWidth()
                                    .clip(RoundedCornerShape(18.dp))
                                    .background(MaterialTheme.colorScheme.surface)
                                    .padding(14.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Column(
                                    Modifier
                                        .weight(1f)
                                        .clickable {
                                            course = item
                                            section = "files"
                                        },
                                    verticalArrangement = Arrangement.spacedBy(3.dp),
                                ) {
                                    Text(item.name, style = MaterialTheme.typography.titleSmall)
                                    Text(
                                        listOf(item.code, item.term)
                                            .filter { it.isNotBlank() }
                                            .joinToString(" · "),
                                        style = MaterialTheme.typography.labelSmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                                TextButton(onClick = { toggleArchive(item.id) }) {
                                    Text(
                                        if (item.id.toString() in archivedIds) "取消归档" else "归档",
                                    )
                                }
                            }
                        }
                    }
                    if (filtered.isEmpty() && error == null) {
                        item {
                            Text(
                                if (showArchived) "没有归档课程。" else "没有进行中的课程。",
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                } else {
                    when (section) {
                        "modules" -> {
                            items(modules, key = { "m-${it.id}" }) { module ->
                                Column(
                                    Modifier
                                        .fillMaxWidth()
                                        .clip(RoundedCornerShape(16.dp))
                                        .background(MaterialTheme.colorScheme.surface)
                                        .padding(14.dp),
                                    verticalArrangement = Arrangement.spacedBy(8.dp),
                                ) {
                                    Text(module.name, style = MaterialTheme.typography.titleSmall)
                                    module.items.forEach { moduleItem ->
                                        Row(
                                            Modifier
                                                .fillMaxWidth()
                                                .clip(RoundedCornerShape(10.dp))
                                                .clickable {
                                                    val current = course ?: return@clickable
                                                    when (moduleItem.type) {
                                                        "Page" -> openDoc(moduleItem.url) {
                                                            api.page(
                                                                current.id,
                                                                moduleItem.pageUrl.ifBlank {
                                                                    moduleItem.url.substringAfterLast('/')
                                                                },
                                                            )
                                                        }
                                                        "Assignment" -> openDoc(moduleItem.url) {
                                                            api.assignmentDoc(current.id, moduleItem.contentId)
                                                        }
                                                        "Discussion" -> openDoc(moduleItem.url) {
                                                            api.discussionDoc(current.id, moduleItem.contentId)
                                                        }
                                                        "File" -> scope.launch {
                                                            runCatching { api.file(moduleItem.contentId) }
                                                                .onSuccess { file ->
                                                                    PreviewHost.open(
                                                                        PreviewRequest(
                                                                            title = file.name,
                                                                            fileName = file.name,
                                                                            expectedSize = file.size,
                                                                            load = { api.download(file, context.cacheDir) },
                                                                            download = {
                                                                                val saved = api.download(file, context.cacheDir)
                                                                                saveToDownloads(context, saved, file.name)
                                                                                "已保存到系统下载目录"
                                                                            },
                                                                        ),
                                                                    )
                                                                }
                                                                .onFailure { toast(context, it.message ?: "文件不可用") }
                                                        }
                                                        else -> openLink(context, moduleItem.url)
                                                    }
                                                }
                                                .padding(vertical = 4.dp),
                                            verticalAlignment = Alignment.CenterVertically,
                                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                                        ) {
                                            Text(
                                                moduleTypeLabel(moduleItem.type),
                                                style = MaterialTheme.typography.labelSmall,
                                                color = MaterialTheme.colorScheme.primary,
                                            )
                                            Text(
                                                moduleItem.title,
                                                style = MaterialTheme.typography.bodyMedium,
                                                modifier = Modifier.weight(1f),
                                            )
                                        }
                                    }
                                    if (module.items.isEmpty()) {
                                        Text(
                                            "模块内没有条目。",
                                            style = MaterialTheme.typography.labelSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                }
                            }
                            if (modules.isEmpty() && error == null) {
                                item { Text("这门课程没有模块。", color = MaterialTheme.colorScheme.onSurfaceVariant) }
                            }
                        }
                        "assignments" -> {
                            items(assignments, key = { "a-${it.id}" }) { assignment ->
                                Column(
                                    Modifier
                                        .fillMaxWidth()
                                        .clip(RoundedCornerShape(16.dp))
                                        .background(MaterialTheme.colorScheme.surface)
                                        .clickable {
                                            val current = course ?: return@clickable
                                            openDoc(assignment.url) {
                                                api.assignmentDoc(current.id, assignment.id)
                                            }
                                        }
                                        .padding(14.dp),
                                    verticalArrangement = Arrangement.spacedBy(3.dp),
                                ) {
                                    Text(assignment.name, style = MaterialTheme.typography.bodyMedium)
                                    Text(
                                        listOf(
                                            if (assignment.dueAt.isBlank()) "无截止时间"
                                            else "截止 ${formatDue(assignment.dueAt)}",
                                            if (assignment.points > 0) "${formatPoints(assignment.points)} 分" else "",
                                        ).filter { it.isNotBlank() }.joinToString(" · "),
                                        style = MaterialTheme.typography.labelSmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                            }
                            if (assignments.isEmpty() && error == null) {
                                item { Text("这门课程没有作业。", color = MaterialTheme.colorScheme.onSurfaceVariant) }
                            }
                        }
                        "announcements" -> {
                            items(announcements, key = { "n-${it.id}" }) { announcement ->
                                Column(
                                    Modifier
                                        .fillMaxWidth()
                                        .clip(RoundedCornerShape(16.dp))
                                        .background(MaterialTheme.colorScheme.surface)
                                        .clickable {
                                            val current = course ?: return@clickable
                                            openDoc(announcement.url) {
                                                api.discussionDoc(current.id, announcement.id)
                                            }
                                        }
                                        .padding(14.dp),
                                    verticalArrangement = Arrangement.spacedBy(3.dp),
                                ) {
                                    Text(announcement.title, style = MaterialTheme.typography.titleSmall)
                                    Text(
                                        announcement.postedAt.replace("T", " ").take(16),
                                        style = MaterialTheme.typography.labelSmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                            }
                            if (announcements.isEmpty() && error == null) {
                                item { Text("这门课程没有公告。", color = MaterialTheme.colorScheme.onSurfaceVariant) }
                            }
                        }
                        "pages" -> {
                            items(pages, key = { "pg-${it.url}" }) { page ->
                                Column(
                                    Modifier
                                        .fillMaxWidth()
                                        .clip(RoundedCornerShape(16.dp))
                                        .background(MaterialTheme.colorScheme.surface)
                                        .clickable {
                                            val current = course ?: return@clickable
                                            openDoc("") { api.pageBody(current.id, page.url) }
                                        }
                                        .padding(14.dp),
                                    verticalArrangement = Arrangement.spacedBy(3.dp),
                                ) {
                                    Text(page.title, style = MaterialTheme.typography.titleSmall)
                                    Text(
                                        "更新于 ${page.updatedAt.replace("T", " ").take(16)}",
                                        style = MaterialTheme.typography.labelSmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                            }
                            if (pages.isEmpty() && error == null) {
                                item { Text("这门课程没有页面。", color = MaterialTheme.colorScheme.onSurfaceVariant) }
                            }
                        }
                        "discussions" -> {
                            items(discussions, key = { "dc-${it.id}" }) { discussion ->
                                Column(
                                    Modifier
                                        .fillMaxWidth()
                                        .clip(RoundedCornerShape(16.dp))
                                        .background(MaterialTheme.colorScheme.surface)
                                        .clickable {
                                            val current = course ?: return@clickable
                                            openDoc(discussion.htmlUrl) { api.discussionBody(current.id, discussion.id) }
                                        }
                                        .padding(14.dp),
                                    verticalArrangement = Arrangement.spacedBy(3.dp),
                                ) {
                                    Text(discussion.title, style = MaterialTheme.typography.titleSmall)
                                    Text(
                                        listOf(
                                            discussion.postedAt.replace("T", " ").take(16),
                                            "${discussion.replies} 条回复",
                                        ).filter { it.isNotBlank() }.joinToString(" · "),
                                        style = MaterialTheme.typography.labelSmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                            }
                            if (discussions.isEmpty() && error == null) {
                                item { Text("这门课程没有讨论。", color = MaterialTheme.colorScheme.onSurfaceVariant) }
                            }
                        }
                        else -> {
                            if (files.isNotEmpty()) {
                                item {
                                    TextButton(
                                        enabled = !exporting,
                                        onClick = {
                                            val current = course ?: return@TextButton
                                            scope.launch {
                                                exporting = true
                                                val result = runCatching { exportAllFiles(api, context, current, files) }
                                                toast(
                                                    context,
                                                    result.fold(
                                                        { "已导出 $it 个文件到下载目录" },
                                                        { "导出失败：${it.message}" },
                                                    ),
                                                )
                                                exporting = false
                                            }
                                        },
                                    ) { Text(if (exporting) "导出中…" else "全部导出到下载目录") }
                                }
                            }
                            items(files, key = { it.id }) { file ->
                                Row(
                                    Modifier
                                        .fillMaxWidth()
                                        .clip(RoundedCornerShape(16.dp))
                                        .background(MaterialTheme.colorScheme.surface)
                                        .clickable {
                                            PreviewHost.open(
                                                PreviewRequest(
                                                    title = file.name,
                                                    fileName = file.name,
                                                    expectedSize = file.size,
                                                    load = { api.download(file, context.cacheDir) },
                                                    download = {
                                                        val saved = api.download(file, context.cacheDir)
                                                        saveToDownloads(context, saved, file.name)
                                                        "已保存到系统下载目录"
                                                    },
                                                ),
                                            )
                                        }
                                        .padding(14.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                    horizontalArrangement = Arrangement.spacedBy(10.dp),
                                ) {
                                    Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                                        Text(file.name, style = MaterialTheme.typography.bodyMedium)
                                        Text(
                                            listOf(formatBytes(file.size), file.updatedAt.take(10))
                                                .filter { it.isNotBlank() }.joinToString(" · "),
                                            style = MaterialTheme.typography.labelSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                }
                            }
                            if (files.isEmpty() && error == null) {
                                item { Text("这门课程没有可读取的文件。", color = MaterialTheme.colorScheme.onSurfaceVariant) }
                            }
                        }
                    }
                }
            }
        }
    }

    if (showTokenDialog) {
        var value by remember { mutableStateOf("") }
        AlertDialog(
            onDismissRequest = { showTokenDialog = false },
            title = { Text("更换 Canvas Token") },
            text = {
                OutlinedTextField(
                    value = value,
                    onValueChange = { value = it },
                    label = { Text("Token") },
                    singleLine = true,
                )
            },
            confirmButton = {
                TextButton(onClick = {
                    if (value.isNotBlank()) {
                        val saved = runCatching { api.saveToken(value) }
                        if (saved.isFailure) {
                            toast(context, saved.exceptionOrNull()?.message ?: "保存失败")
                            return@TextButton
                        }
                        configured = true
                        course = null
                        section = "files"
                        reload++
                    }
                    showTokenDialog = false
                }) { Text("保存") }
            },
            dismissButton = {
                TextButton(onClick = { showTokenDialog = false }) { Text("取消") }
            },
        )
    }

    if (opening) {
        Box(
            Modifier
                .fillMaxSize()
                .background(Color(0x88000000)),
            contentAlignment = Alignment.Center,
        ) { CircularProgressIndicator() }
    }

    reading?.let { doc ->
        CanvasReader(doc) { reading = null }
    }
}

@SuppressLint("SetJavaScriptEnabled")
@Composable
private fun CanvasReader(doc: CanvasDoc, onBack: () -> Unit) {
    BackHandler { onBack() }
    val html = remember(doc) { buildCanvasHtml(doc) }
    Column(
        Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background),
    ) {
        Row(
            Modifier
                .fillMaxWidth()
                .padding(start = 8.dp, end = 16.dp, top = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            TextButton(onClick = onBack) { Text("← 返回") }
            Text(
                doc.title,
                style = MaterialTheme.typography.titleMedium,
                modifier = Modifier.weight(1f),
                maxLines = 2,
            )
        }
        val webViewBg = MaterialTheme.colorScheme.background.toArgb()
        AndroidView(
            modifier = Modifier.fillMaxSize(),
            factory = { viewContext ->
                WebView(viewContext).apply {
                    setBackgroundColor(webViewBg)
                    settings.javaScriptEnabled = true
                    settings.domStorageEnabled = true
                    loadDataWithBaseURL("https://oc.sjtu.edu.cn", html, "text/html", "UTF-8", null)
                }
            },
        )
    }
}

private fun buildCanvasHtml(doc: CanvasDoc): String {
    val title = TextUtils.htmlEncode(doc.title)
    return """<!DOCTYPE html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
body{background:#0F1115;color:#E6E8EC;font:16px/1.7 -apple-system,system-ui,sans-serif;margin:0;padding:16px 18px 80px}
h1{font-size:20px;line-height:1.45;margin:4px 0 16px}
img{max-width:100%;height:auto;border-radius:10px}
a{color:#9DC2FF;word-break:break-word}
pre,code{background:#1D2129;border-radius:8px;padding:2px 6px;white-space:pre-wrap;word-break:break-word;font-size:14px}
pre{padding:12px}
blockquote{border-left:3px solid #3A4150;margin:8px 0;padding-left:12px;color:#A8B0BC}
table{border-collapse:collapse;width:100%}
td,th{border:1px solid #2A303A;padding:6px 8px}
</style></head><body><h1>$title</h1>${doc.html}</body></html>"""
}

/** 批量导出：把课程文件逐个下载并复制到系统下载目录的 Canvas/<课程名>/ 下。 */
private suspend fun exportAllFiles(
    api: com.sjtuhive.app.data.CanvasApi,
    context: android.content.Context,
    course: com.sjtuhive.app.data.CanvasCourse,
    files: List<com.sjtuhive.app.data.CanvasFile>,
): Int = kotlinx.coroutines.withContext(kotlinx.coroutines.Dispatchers.IO) {
    var count = 0
    for (file in files) {
        try {
            val cached = api.download(file, context.cacheDir)
            saveToDownloads(context, cached, file.name)
            count++
        } catch (error: CampusAuthException) {
            throw CampusAuthException(
                if (count > 0) "已导出 $count 个文件后登录失效，请重新登录 jAccount 后再试"
                else error.message ?: "Canvas 登录已失效，请重新登录后再试",
            )
        } catch (_: Exception) {
            // 单个文件失败（如无权限）继续导出其余文件
        }
    }
    count
}
