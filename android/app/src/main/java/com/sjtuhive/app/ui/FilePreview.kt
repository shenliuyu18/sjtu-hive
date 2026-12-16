package com.sjtuhive.app.ui

import android.app.Activity
import android.content.Context
import android.content.ContextWrapper
import android.content.Intent
import android.view.View
import android.graphics.Bitmap
import android.graphics.Color as AndroidColor
import android.graphics.pdf.PdfRenderer
import android.media.MediaPlayer
import android.os.Build
import android.os.ParcelFileDescriptor
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Toast
import com.sjtuhive.app.ui.video.HiveVideoPlayer
import com.sjtuhive.app.ui.video.MediaPlayerVideo
import com.sjtuhive.app.ui.video.HiveVideoSource
import androidx.activity.compose.BackHandler
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.foundation.Image
import androidx.compose.foundation.ScrollState
import androidx.compose.foundation.background
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.gestures.detectTransformGestures
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material.icons.Icons
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Slider
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.runtime.withFrameNanos
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.height
import androidx.compose.material3.OutlinedButton
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.input.pointer.PointerEventPass
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.IntSize
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.content.FileProvider
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import io.legado.app.ui.theme.LocalIsDark
import androidx.webkit.WebViewAssetLoader
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import java.util.zip.ZipFile
import kotlin.math.abs
import kotlin.math.roundToInt

/** 内置预览：云盘文件与邮件附件统一走这个入口。 */
data class PreviewRequest(
    val title: String,
    val expectedSize: Long = -1,
    val fileName: String,
    val load: suspend () -> File,
    /** 返回可展示的提示文案；null 表示该来源不提供下载。 */
    val download: (suspend () -> String)? = null,
)

object PreviewHost {
    var request by mutableStateOf<PreviewRequest?>(null)
        private set

    fun open(request: PreviewRequest) {
        this.request = request
    }

    fun close() {
        request = null
    }
}

private enum class PreviewKind { PDF, IMAGE, TEXT, MARKDOWN, HTML, AUDIO, VIDEO, DOCX, XLSX, PPTX, DOC, PPT, XLS_LEGACY, UNKNOWN }

private data class ZoomAnchor(val scroll: Int, val focus: Float, val zoom: Float)

private fun kindOf(fileName: String): PreviewKind = when (fileName.substringAfterLast('.', "").lowercase()) {
    "pdf" -> PreviewKind.PDF
    "png", "jpg", "jpeg", "gif", "webp", "bmp", "heic", "heif" -> PreviewKind.IMAGE
    "md", "markdown" -> PreviewKind.MARKDOWN
    "html", "htm" -> PreviewKind.HTML
    "txt", "csv", "log", "json", "xml", "yaml", "yml", "ini", "kt", "java", "go", "py", "js", "ts", "css" -> PreviewKind.TEXT
    "mp3", "wav", "m4a", "aac", "flac", "ogg", "opus" -> PreviewKind.AUDIO
    "mp4", "mkv", "webm", "mov", "3gp", "ts" -> PreviewKind.VIDEO
    "docx" -> PreviewKind.DOCX
    "xlsx" -> PreviewKind.XLSX
    "pptx" -> PreviewKind.PPTX
    "doc", "dot" -> PreviewKind.DOC
    "ppt", "pot", "pps" -> PreviewKind.PPT
    "xls", "xlt" -> PreviewKind.XLS_LEGACY
    else -> PreviewKind.UNKNOWN
}

@Composable
fun FilePreviewOverlay() {
    val request = PreviewHost.request ?: return
    FilePreviewScreen(request)
}

@Composable
private fun FilePreviewScreen(request: PreviewRequest) {
    val context = LocalContext.current
    var file by remember(request) { mutableStateOf<File?>(null) }
    var error by remember(request) { mutableStateOf<String?>(null) }
    var loading by remember(request) { mutableStateOf(true) }
    var fullscreen by remember { mutableStateOf(false) }
    var downloading by remember { mutableStateOf(false) }
    val kind = remember(request.fileName) { kindOf(request.fileName) }
    val scope = rememberCoroutineScope()
    var zoom by remember(request) { mutableFloatStateOf(1f) }
    val horizontalScroll = remember(request) { ScrollState(0) }
    var zoomAnchor by remember(request) { mutableStateOf<ZoomAnchor?>(null) }
    val zoomable = kind == PreviewKind.PDF || kind == PreviewKind.PPTX ||
        kind == PreviewKind.DOCX || kind == PreviewKind.XLSX || kind == PreviewKind.TEXT

    // 页面宽度随 zoom 重排后，把手指焦点下的内容留在原位。
    LaunchedEffect(zoom) {
        val anchor = zoomAnchor ?: return@LaunchedEffect
        withFrameNanos { }
        withFrameNanos { }
        val ratio = zoom / anchor.zoom
        val target = anchor.scroll * ratio + anchor.focus * (ratio - 1f)
        horizontalScroll.scrollTo(target.roundToInt().coerceIn(0, horizontalScroll.maxValue))
        zoomAnchor = null
    }

    BackHandler {
        if (fullscreen) fullscreen = false else PreviewHost.close()
    }

    var reloadTick by remember(request) { mutableIntStateOf(0) }
    LaunchedEffect(request, reloadTick) {
        loading = true
        error = null
        runCatching { request.load() }
            .onSuccess { file = it }
            .onFailure { error = it.message ?: "文件读取失败" }
        loading = false
    }

    val activity = context.findActivity()
    val isDarkTheme = LocalIsDark.current
    DisposableEffect(fullscreen) {
        val window = activity?.window
        val controller = window?.let { WindowCompat.getInsetsController(it, it.decorView) }
        if (fullscreen) {
            controller?.systemBarsBehavior =
                WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
            controller?.hide(WindowInsetsCompat.Type.systemBars())
        } else {
            controller?.show(WindowInsetsCompat.Type.systemBars())
        }
        onDispose {
            controller?.isAppearanceLightStatusBars = !isDarkTheme
            controller?.isAppearanceLightNavigationBars = !isDarkTheme
            if (fullscreen) controller?.show(WindowInsetsCompat.Type.systemBars())
        }
    }

    val loadedFile = file
    if (kind == PreviewKind.VIDEO) {
        var videoError by remember(loadedFile) { mutableStateOf<String?>(null) }
        var videoRetry by remember(loadedFile) { mutableIntStateOf(0) }
        var controlsVisible by remember { mutableStateOf(true) }
        var playing by remember { mutableStateOf(false) }
        var videoAspect by remember { mutableStateOf(0f) }
        var engine by remember(loadedFile) { mutableIntStateOf(0) } // 0=Exo 1=MediaPlayer
        var interactionTick by remember { mutableIntStateOf(0) }
        val hasFile = loadedFile != null

        // 沉浸式：activity 窗口 hide（课堂播放器同款，真机验证有效）。
        // 不用 Dialog 承载——部分系统（vivo）在 Dialog 获焦时会强制恢复状态栏。
        DisposableEffect(Unit) {
            val activity = context.findActivity()
            val controller = activity?.window?.let {
                WindowCompat.getInsetsController(it, it.decorView)
            }
            controller?.systemBarsBehavior =
                WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
            controller?.hide(WindowInsetsCompat.Type.systemBars())
            onDispose {
                controller?.show(WindowInsetsCompat.Type.systemBars())
                activity?.requestedOrientation =
                    android.content.pm.ActivityInfo.SCREEN_ORIENTATION_UNSPECIFIED
            }
        }

        // 顶栏与控制条一起自动隐藏（播放中 3 秒）
        LaunchedEffect(controlsVisible, interactionTick, playing) {
            if (controlsVisible && playing) {
                delay(3000)
                controlsVisible = false
            }
        }

        // 按视频宽高比决定横竖屏：横屏视频转横屏，竖屏视频保持竖屏
        DisposableEffect(videoAspect > 1f) {
            val activity = context.findActivity()
            activity?.requestedOrientation = if (videoAspect > 1f) {
                android.content.pm.ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE
            } else {
                android.content.pm.ActivityInfo.SCREEN_ORIENTATION_UNSPECIFIED
            }
            onDispose {
                activity?.requestedOrientation =
                    android.content.pm.ActivityInfo.SCREEN_ORIENTATION_UNSPECIFIED
            }
        }

        Box(Modifier.fillMaxSize().background(Color.Black)) {
                when {
                    // 加载过渡：黑底转圈
                    loadedFile == null && loading -> Box(
                        Modifier.fillMaxSize(),
                        contentAlignment = Alignment.Center,
                    ) {
                        CircularProgressIndicator(color = Color.White)
                    }
                    // 加载失败：错误 + 重试 + 关闭
                    loadedFile == null -> Column(
                        Modifier
                            .fillMaxSize()
                            .padding(32.dp),
                        verticalArrangement = Arrangement.Center,
                        horizontalAlignment = Alignment.CenterHorizontally,
                    ) {
                        Text(error ?: "", color = Color.White, textAlign = TextAlign.Center)
                        Spacer(Modifier.height(16.dp))
                        Button(onClick = { reloadTick++ }) { Text("重试") }
                    }
                    // 播放：双引擎
                    videoError == null && engine == 0 -> HiveVideoPlayer(
                        source = HiveVideoSource.Local(loadedFile),
                        modifier = Modifier.fillMaxSize(),
                        showControls = true,
                        restartKey = videoRetry,
                        controlsVisibleOverride = controlsVisible,
                        onControlsToggle = {
                            interactionTick++
                            controlsVisible = !controlsVisible
                        },
                        onPlayingChange = { playing = it },
                        onReady = { width, height, _ ->
                            if (width > 0 && height > 0) videoAspect = width.toFloat() / height.toFloat()
                        },
                        onError = { engine = 1 },
                    )
                    videoError == null -> MediaPlayerVideo(
                        file = loadedFile,
                        modifier = Modifier.fillMaxSize(),
                        showControls = true,
                        controlsVisibleOverride = controlsVisible,
                        onControlsToggle = {
                            interactionTick++
                            controlsVisible = !controlsVisible
                        },
                        onPlayingChange = { playing = it },
                        onReady = { width, height, _ ->
                            if (width > 0 && height > 0) videoAspect = width.toFloat() / height.toFloat()
                        },
                        onError = { videoError = it },
                    )
                    // 双引擎都失败
                    else -> Column(
                        Modifier
                            .fillMaxSize()
                            .padding(32.dp),
                        verticalArrangement = Arrangement.Center,
                        horizontalAlignment = Alignment.CenterHorizontally,
                    ) {
                        Text(videoError ?: "", color = Color.White, textAlign = TextAlign.Center)
                        Spacer(Modifier.height(16.dp))
                        Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                            Button(onClick = {
                                videoError = null
                                videoRetry++
                                engine = 0
                            }) { Text("重试") }
                            OutlinedButton(onClick = {
                                runCatching {
                                    val uri = androidx.core.content.FileProvider.getUriForFile(
                                        context,
                                        context.packageName + ".files",
                                        loadedFile,
                                    )
                                    context.startActivity(
                                        Intent(Intent.ACTION_VIEW)
                                            .setDataAndType(uri, "video/*")
                                            .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                                            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                                    )
                                }.onFailure {
                                    toast(context, it.message ?: "无法调用系统播放器")
                                }
                            }) { Text("用系统播放器打开", color = Color.White) }
                        }
                    }
                }
                // 顶部浮层：加载期常显；播放期与控制条同步显隐
                AnimatedVisibility(
                    visible = !hasFile || controlsVisible,
                    enter = fadeIn(),
                    exit = fadeOut(),
                    modifier = Modifier.align(Alignment.TopCenter),
                ) {
                    Row(
                        Modifier
                            .fillMaxWidth()
                            .background(
                                Brush.verticalGradient(
                                    listOf(Color.Black.copy(alpha = 0.7f), Color.Transparent),
                                ),
                            )
                            .statusBarsPadding()
                            .padding(horizontal = 4.dp, vertical = 2.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        IconButton(onClick = { PreviewHost.close() }) {
                            Icon(
                                Icons.AutoMirrored.Filled.ArrowBack,
                                contentDescription = "关闭",
                                tint = Color.White,
                            )
                        }
                        Text(
                            request.title,
                            color = Color.White,
                            style = MaterialTheme.typography.bodySmall,
                            maxLines = 1,
                            modifier = Modifier
                                .weight(1f)
                                .padding(end = 4.dp),
                        )
                        if (request.download != null) {
                            TextButton(
                                enabled = !downloading,
                                onClick = {
                                    downloading = true
                                    scope.launch {
                                        runCatching { request.download?.invoke() }
                                            .onSuccess { message ->
                                                if (!message.isNullOrBlank()) toast(context, message)
                                            }
                                            .onFailure { toast(context, it.message ?: "下载失败") }
                                        downloading = false
                                    }
                                },
                            ) { Text(if (downloading) "下载中…" else "下载", color = Color.White) }
                        }
                    }
                }
            }
        return
    }

    Box(
        Modifier
            .fillMaxSize()
            .background(if (fullscreen) Color.Black else MaterialTheme.colorScheme.background),
    ) {
        Column(Modifier.fillMaxSize()) {
            if (!fullscreen) {
                Row(
                    Modifier
                        .fillMaxWidth()
                        .padding(start = 16.dp, end = 8.dp, top = 10.dp, bottom = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Column(Modifier.weight(1f)) {
                        Text(
                            request.title,
                            style = MaterialTheme.typography.titleMedium,
                            maxLines = 2,
                        )
                        Text(
                            request.fileName.substringAfterLast('.', "").uppercase().ifBlank { "文件" },
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    TextButton(onClick = { fullscreen = true }) { Text("全屏") }
                    if (request.download != null) {
                        TextButton(
                            enabled = !downloading,
                            onClick = {
                                downloading = true
                                scope.launch {
                                    runCatching { request.download?.invoke() }
                                        .onSuccess { message ->
                                            if (!message.isNullOrBlank()) toast(context, message)
                                        }
                                        .onFailure { toast(context, it.message ?: "下载失败") }
                                    downloading = false
                                }
                            },
                        ) { Text(if (downloading) "下载中…" else "下载") }
                    }
                    TextButton(onClick = { PreviewHost.close() }) { Text("关闭") }
                }
            }

            Box(
                Modifier
                    .weight(1f)
                    .pinchToZoom(
                        enabled = zoomable && file != null && !loading && error == null,
                    ) { factor, focusX ->
                        val old = zoom
                        val next = (old * factor).coerceIn(1f, 4f)
                        if (next != old) {
                            zoomAnchor = ZoomAnchor(horizontalScroll.value, focusX, old)
                            zoom = next
                        }
                    },
            ) {
                when {
                    loading -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                        Column(horizontalAlignment = Alignment.CenterHorizontally) {
                            CircularProgressIndicator()
                            // 大文件要整份下载完才能本地渲染，给一句说明，避免看起来卡死。
                            val size = request.expectedSize
                            Text(
                                if (size > 0) {
                                    "正在加载 ${(size / 1024 / 1024).coerceAtLeast(1)} MB 文件…"
                                } else {
                                    "正在加载…"
                                },
                                modifier = Modifier.padding(top = 12.dp),
                                style = MaterialTheme.typography.labelMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                    error != null -> Column(
                        Modifier.fillMaxSize().padding(24.dp),
        verticalArrangement = Arrangement.Center,
                        horizontalAlignment = Alignment.CenterHorizontally,
                    ) {
                        Text(
                            error ?: "",
                            color = MaterialTheme.colorScheme.error,
                            textAlign = androidx.compose.ui.text.style.TextAlign.Center,
                        )
                        Spacer(Modifier.height(14.dp))
                        Button(onClick = { reloadTick++ }) { Text("重试") }
                    }
                    file != null -> when (kind) {
                        PreviewKind.PDF -> PdfPreview(file!!, zoom, horizontalScroll)
                        PreviewKind.IMAGE -> ZoomableImage(file!!)
                        PreviewKind.TEXT -> TextPreview(file!!, zoom)
                        PreviewKind.MARKDOWN -> HtmlDocumentPreview(file!!, markdown = true, isDark = isDarkTheme)
                        PreviewKind.HTML -> HtmlDocumentPreview(file!!, markdown = false, isDark = isDarkTheme)
                        PreviewKind.AUDIO -> AudioPreview(file!!, request.title)
                        PreviewKind.VIDEO -> VideoPreview(file!!)
                        PreviewKind.DOCX, PreviewKind.XLSX -> OfficePreview(file!!, request.fileName, zoom)
                        PreviewKind.PPTX -> PptxSlidesPreview(file!!, zoom, horizontalScroll)
                        PreviewKind.DOC -> LegacyOfficePreview(file!!, "doc")
                        PreviewKind.PPT -> LegacyOfficePreview(file!!, "ppt")
                        PreviewKind.XLS_LEGACY -> LegacyOfficePreview(file!!, "xls")
                        PreviewKind.UNKNOWN -> Column(
                            Modifier
                                .fillMaxSize()
                                .padding(24.dp),
                            verticalArrangement = Arrangement.spacedBy(10.dp),
                            horizontalAlignment = Alignment.CenterHorizontally,
                        ) {
                            Text(
                                "暂不支持在应用内预览该格式。",
                                style = MaterialTheme.typography.bodyMedium,
                            )
                            Text(
                                "文件已保存到缓存，可用其他应用打开。",
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                            Button(onClick = {
                                runCatching {
                                    val uri = FileProvider.getUriForFile(
                                        context,
                                        "${context.packageName}.files",
                                        file!!,
                                    )
                                    context.startActivity(
                                        Intent.createChooser(
                                            Intent(Intent.ACTION_VIEW)
                                                .setDataAndType(uri, "*/*")
                                                .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION),
                                            "打开文件",
                                        ),
                                    )
                                }.onFailure { toast(context, it.message ?: "没有可打开该文件的应用") }
                            }) { Text("用其他应用打开") }
                        }
                    }
                }
            }
        }

        if (zoomable && zoom > 1.001f && file != null) {
            TextButton(
                onClick = {
                    zoomAnchor = null
                    zoom = 1f
                    scope.launch { horizontalScroll.scrollTo(0) }
                },
                modifier = Modifier
                    .align(Alignment.BottomEnd)
                    .padding(16.dp)
                    .clip(RoundedCornerShape(20.dp))
                    .background(MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.9f)),
            ) { Text("${(zoom * 100).roundToInt()}% · 复位") }
        }

        if (fullscreen) {
            Row(
                Modifier
                    .align(Alignment.TopEnd)
                    .padding(16.dp)
                    .clip(RoundedCornerShape(24.dp))
                    .background(Color.Black.copy(alpha = 0.6f))
                    .padding(horizontal = 8.dp),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                TextButton(onClick = { fullscreen = false }) { Text("退出全屏", color = Color.White) }
                TextButton(onClick = { PreviewHost.close() }) { Text("关闭", color = Color.White) }
            }
        }
    }
}

/** 双指捏合缩放：只在两指按下时接管手势，单指滚动仍交给内部列表。 */
private fun Modifier.pinchToZoom(
    enabled: Boolean,
    onZoom: (factor: Float, focusX: Float) -> Unit,
): Modifier = if (!enabled) {
    this
} else {
    pointerInput(enabled) {
        awaitEachGesture {
            awaitFirstDown(requireUnconsumed = false, pass = PointerEventPass.Initial)
            var lastDistance = 0f
            while (true) {
                val event = awaitPointerEvent(PointerEventPass.Initial)
                val pressed = event.changes.filter { it.pressed }
                if (pressed.size >= 2) {
                    val first = pressed[0].position
                    val second = pressed[1].position
                    val distance = (first - second).getDistance()
                    // 第一帧只建立基线，避免第二根手指落下时跳变。
                    if (lastDistance > 0f && distance > 0f) {
                        val factor = distance / lastDistance
                        if (abs(factor - 1f) > 0.003f) {
                            onZoom(factor, (first.x + second.x) / 2f)
                        }
                    }
                    lastDistance = distance
                    pressed.forEach { it.consume() }
                } else {
                    lastDistance = 0f
                }
                if (event.changes.none { it.pressed }) break
            }
        }
    }
}

@Composable
private fun ZoomableImage(file: File) {
    // 大图解码放到后台线程，避免打开预览时主线程卡住一帧以上。
    val decoded = remember(file) { mutableStateOf<Bitmap?>(null) }
    var decoding by remember(file) { mutableStateOf(true) }
    LaunchedEffect(file) {
        decoding = true
        decoded.value = withContext(Dispatchers.IO) {
            runCatching { decodePreviewBitmap(file) }.getOrNull()
        }
        decoding = false
    }
    val bitmap = decoded.value
    if (bitmap == null) {
        Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
            if (decoding) CircularProgressIndicator() else Text("图片无法解码")
        }
        return
    }
    var scale by remember { mutableFloatStateOf(1f) }
    var offset by remember { mutableStateOf(Offset.Zero) }
    var viewport by remember { mutableStateOf(IntSize.Zero) }

    fun clampOffset(value: Offset, currentScale: Float): Offset {
        if (currentScale <= 1f || viewport.width <= 0 || viewport.height <= 0) return Offset.Zero
        val imageRatio = bitmap.width.toFloat() / bitmap.height.coerceAtLeast(1)
        val viewRatio = viewport.width.toFloat() / viewport.height.coerceAtLeast(1)
        val baseW: Float
        val baseH: Float
        if (imageRatio > viewRatio) {
            baseW = viewport.width.toFloat()
            baseH = baseW / imageRatio
        } else {
            baseH = viewport.height.toFloat()
            baseW = baseH * imageRatio
        }
        val maxX = ((baseW * currentScale - viewport.width) / 2f).coerceAtLeast(0f)
        val maxY = ((baseH * currentScale - viewport.height) / 2f).coerceAtLeast(0f)
        return Offset(value.x.coerceIn(-maxX, maxX), value.y.coerceIn(-maxY, maxY))
    }

    Box(
        Modifier
            .fillMaxSize()
            .background(Color.Black)
            .onSizeChanged { viewport = it }
            .pointerInput(Unit) {
                detectTransformGestures { centroid, pan, zoom, _ ->
                    val next = (scale * zoom).coerceIn(1f, 6f)
                    if (next <= 1f) {
                        scale = 1f
                        offset = Offset.Zero
                    } else {
                        // 以双指中心为锚：锚点下的像素在缩放前后保持不动。
                        val ratio = next / scale
                        val anchored = centroid - (centroid - offset) * ratio
                        offset = clampOffset(anchored + pan, next)
                        scale = next
                    }
                }
            }
            .pointerInput(Unit) {
                detectTapGestures(
                    onDoubleTap = {
                        scale = if (scale > 1f) 1f else 2.5f
                        offset = Offset.Zero
                    },
                )
            },
        contentAlignment = Alignment.Center,
    ) {
        Image(
            bitmap = bitmap.asImageBitmap(),
            contentDescription = null,
            contentScale = ContentScale.Fit,
            modifier = Modifier
                .fillMaxSize()
                .graphicsLayer(
                    scaleX = scale,
                    scaleY = scale,
                    translationX = offset.x,
                    translationY = offset.y,
                ),
        )
    }
}

@Composable
private fun PdfPreview(file: File, zoom: Float, horizontal: ScrollState) {
    var session by remember(file) { mutableStateOf<PdfSession?>(null) }
    var error by remember(file) { mutableStateOf<String?>(null) }
    val density = LocalDensity.current

    LaunchedEffect(file) {
        error = null
        val opened = withContext(Dispatchers.IO) {
            runCatching { PdfSession(file) }.getOrElse { null }
        }
        if (opened == null) error = "PDF 渲染失败" else session = opened
    }
    DisposableEffect(file) {
        onDispose { session?.close() }
    }

    BoxWithConstraints(Modifier.fillMaxSize().background(MaterialTheme.colorScheme.background)) {
        val current = session
        when {
            error != null -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                Text(error ?: "", color = MaterialTheme.colorScheme.error)
            }
            current == null -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                Column(horizontalAlignment = Alignment.CenterHorizontally) {
                    CircularProgressIndicator()
                    Text("正在渲染 PDF…", modifier = Modifier.padding(top = 12.dp))
                }
            }
            else -> {
                val renderZoom = (zoom * 10f).roundToInt() / 10f
                val pageWidth = maxWidth * renderZoom
                val targetWidth = with(density) { pageWidth.toPx() }.toInt().coerceIn(480, 2200)
                Box(Modifier.fillMaxSize().horizontalScroll(horizontal)) {
                    LazyColumn(Modifier.width(pageWidth).fillMaxHeight()) {
                        items(current.pageCount) { index ->
                            PdfPage(session = current, index = index, targetWidth = targetWidth)
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun PdfPage(session: PdfSession, index: Int, targetWidth: Int) {
    var rendered by remember(session, index) { mutableStateOf<Bitmap?>(null) }
    LaunchedEffect(session, index, targetWidth) {
        if (rendered != null) delay(80)
        rendered = withContext(Dispatchers.IO) {
            session.render(index, targetWidth)?.also {
                // 顺手预热下一页，滚动时不必再等一次首次渲染。
                session.render(index + 1, targetWidth)
            }
        }
    }
    val page = rendered
    if (page != null) {
        Image(
            bitmap = page.asImageBitmap(),
            contentDescription = "第 ${index + 1} 页",
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 8.dp, vertical = 4.dp),
        )
    } else {
        Box(
            Modifier
                .fillMaxWidth()
                .aspectRatio(1f / 1.414f)
                .padding(horizontal = 8.dp, vertical = 4.dp)
                .background(MaterialTheme.colorScheme.surfaceVariant),
            contentAlignment = Alignment.Center,
        ) { CircularProgressIndicator() }
    }
}

/**
 * 整份 PDF 共用一个 PdfRenderer。此前每页都重新 open 一次文件，
 * 翻页和多页缩放都要重复付解析成本；这里改为复用并缓存已渲染页。
 */
private class PdfSession(file: File) : AutoCloseable {
    private val descriptor = ParcelFileDescriptor.open(file, ParcelFileDescriptor.MODE_READ_ONLY)
    private val renderer = PdfRenderer(descriptor)
    private val lock = Any()
    private val cache = object : LinkedHashMap<Long, Bitmap>(8, 0.75f, true) {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<Long, Bitmap>?): Boolean =
            size > 8
    }
    val pageCount: Int = renderer.pageCount

    fun render(index: Int, targetWidth: Int): Bitmap? = synchronized(lock) {
        if (index !in 0 until pageCount) return null
        val key = (index.toLong() shl 32) or targetWidth.toLong()
        cache[key]?.let { return it }
        runCatching {
            renderer.openPage(index).use { page ->
                val ratio = page.height.toFloat() / page.width.toFloat()
                val height = (targetWidth * ratio).toInt().coerceAtLeast(1)
                val bitmap = Bitmap.createBitmap(targetWidth, height, Bitmap.Config.ARGB_8888)
                bitmap.eraseColor(AndroidColor.WHITE)
                page.render(bitmap, null, null, PdfRenderer.Page.RENDER_MODE_FOR_DISPLAY)
                cache[key] = bitmap
                bitmap
            }
        }.getOrNull()
    }

    override fun close() {
        synchronized(lock) {
            cache.clear()
            runCatching { renderer.close() }
            runCatching { descriptor.close() }
        }
    }
}

/**
 * 解码预览图片：最长边超过 2048px 时按采样率缩小，避免超大图占满内存；
 * Android 9+ 走 ImageDecoder，顺带按 EXIF 方向自动转正。
 */
private fun decodePreviewBitmap(file: File): Bitmap? {
    val bounds = android.graphics.BitmapFactory.Options().apply { inJustDecodeBounds = true }
    android.graphics.BitmapFactory.decodeFile(file.absolutePath, bounds)
    val longest = maxOf(bounds.outWidth, bounds.outHeight)
    if (longest <= 0) return null
    var sample = 1
    while (longest / sample > 2048) sample *= 2
    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
        return runCatching {
            val source = android.graphics.ImageDecoder.createSource(file)
            android.graphics.ImageDecoder.decodeBitmap(source) { decoder, _, _ ->
                decoder.setTargetSampleSize(sample)
                decoder.allocator = android.graphics.ImageDecoder.ALLOCATOR_SOFTWARE
            }
        }.getOrNull()
    }
    val options = android.graphics.BitmapFactory.Options().apply { inSampleSize = sample }
    return android.graphics.BitmapFactory.decodeFile(file.absolutePath, options)
}

@Composable
private fun PptxSlidesPreview(file: File, zoom: Float, horizontal: ScrollState) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    // 解析 zip / 版式要读不少 XML，放到 IO 线程，避免打开时卡住首帧。
    var document by remember(file) { mutableStateOf<PptxDocument?>(null) }
    var parseFailed by remember(file) { mutableStateOf(false) }
    LaunchedEffect(file) {
        val parsed = withContext(Dispatchers.IO) {
            runCatching { PptxDocument(file, context.cacheDir) }.getOrNull()
        }
        if (parsed == null) parseFailed = true else document = parsed
    }
    var playing by remember { mutableStateOf<File?>(null) }
    var preparing by remember { mutableStateOf(false) }
    DisposableEffect(file) {
        onDispose { document?.close() }
    }
    BackHandler(enabled = playing != null) { playing = null }
    val doc = document
    if (doc == null) {
        Box(Modifier.fillMaxSize().background(Color(0xFF111317)), contentAlignment = Alignment.Center) {
            if (parseFailed) {
                Text("幻灯片解析失败", color = MaterialTheme.colorScheme.error)
            } else {
                Column(horizontalAlignment = Alignment.CenterHorizontally) {
                    CircularProgressIndicator(color = Color.White)
                    Text("正在解析幻灯片…", color = Color.White, modifier = Modifier.padding(top = 12.dp))
                }
            }
        }
        return
    }
    Box(Modifier.fillMaxSize().background(Color(0xFF111317))) {
        BoxWithConstraints(Modifier.fillMaxSize()) {
            val density = LocalDensity.current
            val renderZoom = (zoom * 10f).roundToInt() / 10f
            val pageWidth = maxWidth * renderZoom
            val targetWidth = with(density) { pageWidth.toPx() }.toInt().coerceIn(480, 2200)
            Box(Modifier.fillMaxSize().horizontalScroll(horizontal)) {
                LazyColumn(Modifier.width(pageWidth).fillMaxHeight()) {
                    items(doc.slideCount) { index ->
                        PptxSlidePage(
                            document = doc,
                            index = index,
                            targetWidth = targetWidth,
                            videoPart = doc.videoOf(index),
                            onPlay = { part ->
                                if (!preparing) {
                                    preparing = true
                                    scope.launch {
                                        val video = downloadWithRetry {
                                            runCatching { doc.videoFile(part) }.getOrNull()
                                        }
                                        if (video != null) playing = video
                                        preparing = false
                                    }
                                }
                            },
                        )
                    }
                }
            }
        }
        if (playing != null) {
            Box(Modifier.fillMaxSize().background(Color.Black)) {
                VideoPreview(playing!!)
                TextButton(
                    onClick = { playing = null },
                    modifier = Modifier
                        .align(Alignment.TopEnd)
                        .padding(8.dp)
                        .clip(RoundedCornerShape(24.dp))
                        .background(Color.Black.copy(alpha = 0.55f)),
                ) { Text("关闭", color = Color.White) }
            }
        }
        if (preparing) {
            Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                CircularProgressIndicator()
            }
        }
    }
}

@Composable
private fun PptxSlidePage(
    document: PptxDocument,
    index: Int,
    targetWidth: Int,
    videoPart: String?,
    onPlay: (String) -> Unit,
) {
    var bitmap by remember(document, index) { mutableStateOf<Bitmap?>(null) }
    LaunchedEffect(document, index, targetWidth) {
        if (bitmap != null) delay(80)
        bitmap = withContext(Dispatchers.IO) {
            runCatching { document.render(index, targetWidth) }.getOrNull()
        }
    }
    val image = bitmap
    Box(
        Modifier
            .fillMaxWidth()
            .padding(horizontal = 8.dp, vertical = 4.dp),
    ) {
        if (image != null) {
            Image(
                bitmap = image.asImageBitmap(),
                contentDescription = "第 ${index + 1} 页",
                modifier = Modifier.fillMaxWidth(),
            )
        } else {
            Box(
                Modifier
                    .fillMaxWidth()
                    .aspectRatio(1f / document.aspectRatio)
                    .background(Color(0xFF1B1E24)),
                contentAlignment = Alignment.Center,
            ) { CircularProgressIndicator() }
        }
        if (videoPart != null && image != null) {
            TextButton(
                onClick = { onPlay(videoPart) },
                modifier = Modifier
                    .align(Alignment.Center)
                    .clip(RoundedCornerShape(24.dp))
                    .background(Color.Black.copy(alpha = 0.6f)),
            ) { Text("▶ 播放视频", color = Color.White) }
        }
    }
}

@Composable
private fun RichHtmlPreview(html: String, isDark: Boolean) {
    val context = LocalContext.current
    val webView = remember { WebView(context) }
    val loaded = remember { arrayOfNulls<String>(1) }
    DisposableEffect(webView) {
        onDispose { webView.destroy() }
    }
    AndroidView(
        modifier = Modifier.fillMaxSize(),
        factory = {
            webView.apply {
                settings.javaScriptEnabled = false
                settings.blockNetworkImage = true
                settings.loadsImagesAutomatically = false
                settings.domStorageEnabled = false
                settings.allowFileAccess = false
                // WebView 自己处理双指缩放，避免与 Compose 手势互相抢事件。
                settings.setSupportZoom(true)
                settings.builtInZoomControls = true
                settings.displayZoomControls = false
                webViewClient = object : WebViewClient() {
                    override fun shouldOverrideUrlLoading(
                        view: WebView?,
                        request: WebResourceRequest?,
                    ): Boolean {
                        val url = request?.url?.toString() ?: return true
                        return HiveLinkRouter.open(context, url)
                    }
                }
            }
        },
        update = { view ->
            if (loaded[0] != html) {
                loaded[0] = html
                val background = if (isDark) "#16181D" else "#FFFFFF"
                val ink = if (isDark) "#E8EAED" else "#1A1C1F"
                val link = if (isDark) "#8AB4F8" else "#1A73E8"
                val rule = if (isDark) "#30343B" else "#E5E7EB"
                val css = """
                    body{background:$background;color:$ink;font:16px/1.7 -apple-system,system-ui,sans-serif;margin:0;padding:8px 4px 32px;word-break:break-word}
                    h1,h2,h3,h4{line-height:1.35;margin:18px 0 8px}
                    a{color:$link}
                    img{max-width:100%;height:auto;border-radius:8px}
                    pre,code{background:$rule;border-radius:8px;padding:2px 6px;white-space:pre-wrap;word-break:break-word;font-size:14px}
                    pre{padding:12px}
                    blockquote{border-left:3px solid $rule;margin:8px 0;padding-left:12px;opacity:.85}
                    table{max-width:100%;border-collapse:collapse}
                    td,th{border:1px solid $rule;padding:4px 6px}
                """.trimIndent()
                view.loadDataWithBaseURL(
                    "about:blank",
                    "<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">" +
                        "<style>$css</style>$html",
                    "text/html",
                    "UTF-8",
                    null,
                )
            }
        },
    )
}

private fun markdownToHtml(source: String): String {
    val output = StringBuilder()
    var inCode = false
    var inList = false
    fun closeList() {
        if (inList) {
            output.append("</ul>")
            inList = false
        }
    }
    source.lines().forEach { line ->
        val trimmed = line.trim()
        if (trimmed.startsWith("```")) {
            closeList()
            if (inCode) {
                output.append("</code></pre>")
                inCode = false
            } else {
                output.append("<pre><code>")
                inCode = true
            }
            return@forEach
        }
        if (inCode) {
            output.append(escapeHtml(line)).append('\n')
            return@forEach
        }
        when {
            trimmed.isEmpty() -> closeList()
            trimmed.startsWith("#") -> {
                closeList()
                val level = trimmed.takeWhile { it == '#' }.length.coerceAtMost(6)
                output.append("<h$level>")
                    .append(markdownInline(trimmed.drop(level).trim()))
                    .append("</h$level>")
            }
            trimmed.startsWith("- ") || trimmed.startsWith("* ") -> {
                if (!inList) {
                    output.append("<ul>")
                    inList = true
                }
                output.append("<li>")
                    .append(markdownInline(trimmed.drop(2)))
                    .append("</li>")
            }
            trimmed.startsWith("> ") -> {
                closeList()
                output.append("<blockquote>")
                    .append(markdownInline(trimmed.drop(2)))
                    .append("</blockquote>")
            }
            trimmed == "---" || trimmed == "***" -> {
                closeList()
                output.append("<hr>")
            }
            else -> {
                closeList()
                output.append("<p>").append(markdownInline(trimmed)).append("</p>")
            }
        }
    }
    if (inCode) output.append("</code></pre>")
    closeList()
    return output.toString()
}

private fun markdownInline(source: String): String {
    var text = escapeHtml(source)
    text = Regex("`([^`]+)`").replace(text) { "<code>${it.groupValues[1]}</code>" }
    text = Regex("!\\[([^\\]]*)\\]\\(([^)]+)\\)").replace(text) {
        "<img alt=\"${it.groupValues[1]}\" src=\"${it.groupValues[2]}\">"
    }
    text = Regex("\\[([^\\]]+)\\]\\(([^)]+)\\)").replace(text) {
        "<a href=\"${it.groupValues[2]}\">${it.groupValues[1]}</a>"
    }
    text = Regex("\\*\\*([^*]+)\\*\\*").replace(text) { "<strong>${it.groupValues[1]}</strong>" }
    text = Regex("\\*([^*]+)\\*").replace(text) { "<em>${it.groupValues[1]}</em>" }
    return text
}

private fun escapeHtml(value: String): String = value
    .replace("&", "&amp;")
    .replace("<", "&lt;")
    .replace(">", "&gt;")
    .replace("\"", "&quot;")

@Composable
private fun TextPreview(file: File, zoom: Float) {
    val content = rememberAsyncText(file)
    val base = MaterialTheme.typography.bodySmall
    when {
        content == null -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
            CircularProgressIndicator()
        }
        else -> SelectionContainer {
            Text(
                content,
                modifier = Modifier
                    .fillMaxSize()
                    .verticalScroll(rememberScrollState())
                    .padding(16.dp),
                style = base.copy(
                    fontSize = (base.fontSize.value * zoom).sp,
                    lineHeight = (base.lineHeight.value * zoom).sp,
                ),
                fontFamily = FontFamily.Monospace,
            )
        }
    }
}

/** Markdown / HTML：读盘与转换在后台线程完成，切回页面时直接命中缓存。 */
@Composable
private fun HtmlDocumentPreview(file: File, markdown: Boolean, isDark: Boolean) {
    val html = rememberAsyncDocument(file, markdown)
    if (html == null) {
        Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) { CircularProgressIndicator() }
        return
    }
    RichHtmlPreview(html = html, isDark = isDark)
}

@Composable
private fun rememberAsyncText(file: File): String? {
    var text by remember(file) { mutableStateOf<String?>(null) }
    LaunchedEffect(file) {
        text = withContext(Dispatchers.IO) { rememberText(file) }
    }
    return text
}

@Composable
private fun rememberAsyncDocument(file: File, markdown: Boolean): String? {
    var html by remember(file, markdown) { mutableStateOf(previewDocumentCache[file.absolutePath + "|" + markdown]) }
    LaunchedEffect(file, markdown) {
        if (html != null) return@LaunchedEffect
        val built = withContext(Dispatchers.IO) {
            val raw = rememberText(file)
            if (markdown) markdownToHtml(raw) else raw
        }
        previewDocumentCache[file.absolutePath + "|" + markdown] = built
        html = built
    }
    return html
}

// 文档转换结果按「路径 + 是否 Markdown」缓存，避免切页/旋转后重复解析。
private val previewDocumentCache = ConcurrentHashMap<String, String>()

private fun rememberText(file: File): String {
    if (file.length() > 4L * 1024 * 1024) return "文件过大，暂不预览文本。"
    val bytes = runCatching { file.readBytes() }.getOrElse { return "无法读取文件：${it.message}" }
    return decodeText(bytes)
}

private fun decodeText(bytes: ByteArray): String {
    val utf8 = runCatching {
        Charsets.UTF_8.newDecoder().decode(java.nio.ByteBuffer.wrap(bytes)).toString()
    }.getOrNull()
    if (utf8 != null) return utf8
    return runCatching { String(bytes, charset("GBK")) }.getOrDefault(String(bytes, Charsets.ISO_8859_1))
}

@Composable
private fun AudioPreview(file: File, title: String) {
    var playing by remember { mutableStateOf(false) }
    var position by remember { mutableIntStateOf(0) }
    var duration by remember { mutableIntStateOf(0) }
    val player = remember(file) { MediaPlayer() }

    DisposableEffect(file) {
        runCatching {
            player.setDataSource(file.absolutePath)
            player.prepare()
            duration = player.duration
        }
        onDispose {
            runCatching { player.release() }
        }
    }
    LaunchedEffect(player) {
        while (true) {
            if (runCatching { player.isPlaying }.getOrDefault(false)) {
                position = runCatching { player.currentPosition }.getOrDefault(position)
            }
            delay(400)
        }
    }

    Column(
        Modifier
            .fillMaxSize()
            .padding(24.dp),
        verticalArrangement = Arrangement.spacedBy(16.dp, Alignment.CenterVertically),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Text(title, style = MaterialTheme.typography.titleMedium)
        Text(formatClock(position) + " / " + formatClock(duration))
        Slider(
            value = if (duration > 0) position.toFloat() / duration else 0f,
            onValueChange = { ratio ->
                val target = (ratio * duration).toInt()
                position = target
                runCatching { player.seekTo(target) }
            },
        )
        Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
            TextButton(onClick = {
                runCatching {
                    if (player.isPlaying) {
                        player.pause()
                        playing = false
                    } else {
                        player.start()
                        playing = true
                    }
                }
            }) { Text(if (playing) "暂停" else "播放") }
            TextButton(onClick = {
                runCatching {
                    player.seekTo(0)
                    position = 0
                }
            }) { Text("回到开头") }
        }
    }
}

private fun formatClock(ms: Int): String {
    val total = (ms / 1000).coerceAtLeast(0)
    return "%d:%02d".format(total / 60, total % 60)
}

@Composable
private fun VideoPreview(file: File, restartKey: Any? = null, onError: (String) -> Unit = {}) {
    // 双引擎：ExoPlayer 先行（网络流/标准 MP4），解析不兼容时无感降级到
    // MediaPlayer（系统解析器更宽容），降级也失败才把错误浮出来。
    var engine by remember(file) { mutableStateOf(0) } // 0=ExoPlayer 1=MediaPlayer
    var exoFailed by remember(file, restartKey) { mutableStateOf(false) }
    if (engine == 0 && !exoFailed) {
        HiveVideoPlayer(
            source = HiveVideoSource.Local(file),
            modifier = Modifier.fillMaxSize(),
            showControls = true,
            restartKey = restartKey,
            onError = {
                exoFailed = true
            },
        )
    } else {
        MediaPlayerVideo(
            file = file,
            modifier = Modifier.fillMaxSize(),
            showControls = true,
            onError = onError,
        )
    }
}

/** 带一次重试的下载：网络切换或媒体服务抖动时偶发 connection abort。 */
private suspend fun downloadWithRetry(attempt: () -> java.io.File?): java.io.File? {
    var result: java.io.File? = null
    repeat(2) { round ->
        if (result == null) {
            runCatching { attempt() }.onSuccess { if (it != null) result = it }
            if (result == null && round == 0) kotlinx.coroutines.delay(800)
        }
    }
    return result
}

private object LegacyFileStore {
    private val files = ConcurrentHashMap<String, File>()

    fun register(file: File): String {
        val token = UUID.randomUUID().toString().replace("-", "")
        files[token] = file
        return token
    }

    fun remove(token: String) {
        files.remove(token)
    }

    fun find(token: String): File? = files[token]
}

/** 旧版二进制 Office（doc/ppt/xls）由随包的 JS 引擎渲染在 WebView 中。 */
@Composable
private fun LegacyOfficePreview(file: File, kind: String) {
    val context = LocalContext.current
    val token = remember(file) { LegacyFileStore.register(file) }
    DisposableEffect(token) {
        onDispose { LegacyFileStore.remove(token) }
    }
    val url = "https://appassets.androidplatform.net/assets/legacy/viewer.html?kind=$kind&file=/user/$token"
    val loader = remember(context) {
        WebViewAssetLoader.Builder()
            .addPathHandler("/assets/", WebViewAssetLoader.AssetsPathHandler(context))
            .addPathHandler(
                "/user/",
                object : WebViewAssetLoader.PathHandler {
                    override fun handle(path: String): WebResourceResponse? {
                        val target = LegacyFileStore.find(path.trim('/')) ?: return null
                        return WebResourceResponse("application/octet-stream", null, target.inputStream())
                    }
                },
            )
            .build()
    }
    AndroidView(
        factory = { ctx ->
            WebView(ctx).apply {
                setBackgroundColor(AndroidColor.rgb(242, 243, 245))
                settings.javaScriptEnabled = true
                settings.domStorageEnabled = true
                settings.allowFileAccess = false
                settings.allowContentAccess = false
                settings.setSupportZoom(true)
                settings.builtInZoomControls = true
                settings.displayZoomControls = false
                webViewClient = object : WebViewClient() {
                    override fun shouldInterceptRequest(
                        view: WebView,
                        request: WebResourceRequest,
                    ): WebResourceResponse? = loader.shouldInterceptRequest(request.url)
                }
                tag = url
                loadUrl(url)
            }
        },
        update = { view ->
            if (view.tag != url) {
                view.tag = url
                view.loadUrl(url)
            }
        },
        onRelease = { view ->
            view.loadUrl("about:blank")
            view.destroy()
        },
        modifier = Modifier.fillMaxSize(),
    )
}

@Composable
private fun OfficePreview(file: File, fileName: String, zoom: Float) {
    var text by remember(file) { mutableStateOf<String?>(null) }
    var error by remember(file) { mutableStateOf<String?>(null) }
    var loading by remember(file) { mutableStateOf(true) }

    LaunchedEffect(file, fileName) {
        loading = true
        withContext(Dispatchers.IO) {
            runCatching { OfficeText.extract(file, fileName) }
                .onSuccess { text = it.ifBlank { "文档没有可提取的文字内容。" } }
                .onFailure { error = it.message ?: "文档解析失败" }
        }
        loading = false
    }

    when {
        loading -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
            Column(horizontalAlignment = Alignment.CenterHorizontally) {
                CircularProgressIndicator()
                Text("正在解析文档…", modifier = Modifier.padding(top = 12.dp))
            }
        }
        error != null -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
            Text(error ?: "", color = MaterialTheme.colorScheme.error)
        }
        else -> SelectionContainer {
            val base = MaterialTheme.typography.bodyMedium
            Text(
                text.orEmpty(),
                modifier = Modifier
                    .fillMaxSize()
                    .verticalScroll(rememberScrollState())
                    .padding(16.dp),
                style = base.copy(
                    fontSize = (base.fontSize.value * zoom).sp,
                    lineHeight = (base.lineHeight.value * zoom).sp,
                ),
            )
        }
    }
}

/** docx/xlsx/pptx 本质是 zip + XML，这里做轻量文字提取，避免引入重型渲染库。 */
private object OfficeText {

    fun extract(file: File, fileName: String): String {
        val ext = fileName.substringAfterLast('.', "").lowercase()
        return ZipFile(file).use { zip ->
            when (ext) {
                "docx" -> docx(zip)
                "xlsx" -> xlsx(zip)
                else -> ""
            }
        }
    }

    private fun zipText(zip: ZipFile, name: String): String? = runCatching {
        zip.getEntry(name)?.let { entry ->
            zip.getInputStream(entry).use { it.readBytes().toString(Charsets.UTF_8) }
        }
    }.getOrNull()

    private fun docx(zip: ZipFile): String {
        val xml = zipText(zip, "word/document.xml") ?: return ""
        return Regex("<w:p[ >].*?</w:p>", RegexOption.DOT_MATCHES_ALL)
            .findAll(xml)
            .map { paragraph ->
                Regex("<w:t[^>]*>(.*?)</w:t>", RegexOption.DOT_MATCHES_ALL)
                    .findAll(paragraph.value)
                    .joinToString("") { unescape(it.groupValues[1]) }
            }
            .joinToString("\n")
            .replace(Regex("\n{3,}"), "\n\n")
            .trim()
    }

    private fun xlsx(zip: ZipFile): String {
        val shared = Regex("<si>(.*?)</si>", RegexOption.DOT_MATCHES_ALL)
            .findAll(zipText(zip, "xl/sharedStrings.xml").orEmpty())
            .map { entry ->
                Regex("<t[^>]*>(.*?)</t>", RegexOption.DOT_MATCHES_ALL)
                    .findAll(entry.groupValues[1])
                    .joinToString("") { unescape(it.groupValues[1]) }
            }
            .toList()
        val sheetNames = zip.entries().toList()
            .map { it.name }
            .filter { it.startsWith("xl/worksheets/sheet") && it.endsWith(".xml") }
            .sorted()
        if (sheetNames.isEmpty()) return ""
        val builder = StringBuilder()
        sheetNames.forEachIndexed { sheetIndex, name ->
            if (sheetIndex > 0) builder.append("\n\n")
            if (sheetNames.size > 1) builder.append("工作表 ${sheetIndex + 1}\n")
            val xml = zipText(zip, name).orEmpty()
            Regex("<row[^>]*>(.*?)</row>", RegexOption.DOT_MATCHES_ALL)
                .findAll(xml)
                .forEach { row ->
                    val cells = Regex("<c([^>]*)>(.*?)</c>", RegexOption.DOT_MATCHES_ALL)
                        .findAll(row.groupValues[1])
                        .map { cell ->
                            val attrs = cell.groupValues[1]
                            val inner = cell.groupValues[2]
                            val inline = Regex("<t[^>]*>(.*?)</t>", RegexOption.DOT_MATCHES_ALL)
                                .findAll(inner)
                                .joinToString("") { unescape(it.groupValues[1]) }
                            val value = Regex("<v>(.*?)</v>", RegexOption.DOT_MATCHES_ALL)
                                .find(inner)?.groupValues?.get(1)
                            when {
                                attrs.contains("t=\"s\"") -> shared.getOrNull(value?.toIntOrNull() ?: -1).orEmpty()
                                inline.isNotEmpty() -> inline
                                else -> unescape(value.orEmpty())
                            }
                        }
                        .filter { it.isNotBlank() }
                        .joinToString("  ")
                    if (cells.isNotBlank()) builder.append(cells).append('\n')
                }
        }
        return builder.toString().trim()
    }

    private fun unescape(value: String): String = value
        .replace("&lt;", "<")
        .replace("&gt;", ">")
        .replace("&quot;", "\"")
        .replace("&apos;", "'")
        .replace("&amp;", "&")
}

private fun Context.findActivity(): Activity? {
    var current: Context? = this
    while (current is ContextWrapper) {
        if (current is Activity) return current
        current = current.baseContext
    }
    return current as? Activity
}

private fun toast(context: Context, message: String) {
    Toast.makeText(context, message, Toast.LENGTH_SHORT).show()
}

/** 把缓存文件写进系统“下载”目录，供预览页的下载按钮使用。 */
fun saveToDownloads(context: Context, file: File, displayName: String) {
    val resolver = context.contentResolver
    val values = android.content.ContentValues().apply {
        put(android.provider.MediaStore.Downloads.DISPLAY_NAME, displayName)
        put(android.provider.MediaStore.Downloads.RELATIVE_PATH, android.os.Environment.DIRECTORY_DOWNLOADS)
        put(android.provider.MediaStore.Downloads.IS_PENDING, 1)
    }
    val uri = resolver.insert(android.provider.MediaStore.Downloads.EXTERNAL_CONTENT_URI, values)
        ?: error("无法创建下载文件")
    try {
        resolver.openOutputStream(uri)?.use { output ->
            file.inputStream().use { it.copyTo(output) }
        } ?: error("无法写入下载文件")
        values.clear()
        values.put(android.provider.MediaStore.Downloads.IS_PENDING, 0)
        resolver.update(uri, values, null, null)
    } catch (error: Exception) {
        runCatching { resolver.delete(uri, null, null) }
        throw error
    }
}
