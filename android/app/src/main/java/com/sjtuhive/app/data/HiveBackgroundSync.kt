package com.sjtuhive.app.data

import android.content.Context
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.NetworkType
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import java.time.LocalDateTime
import java.util.concurrent.TimeUnit

/** 自动同步间隔（分钟，0 = 关闭），WorkManager 最短 15 分钟。 */
object HiveSyncPrefs {
    private const val PREFS = "hive_sync"
    private const val KEY_MAIL = "mail_interval"
    private const val KEY_CANVAS = "canvas_interval"

    fun mailInterval(context: Context): Int =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getInt(KEY_MAIL, 15)

    fun setMailInterval(context: Context, minutes: Int) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            .edit().putInt(KEY_MAIL, minutes).apply()
    }

    fun canvasInterval(context: Context): Int =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getInt(KEY_CANVAS, 30)

    fun setCanvasInterval(context: Context, minutes: Int) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            .edit().putInt(KEY_CANVAS, minutes).apply()
    }

    fun lastRun(context: Context, key: String): Long =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getLong("last_$key", 0L)

    fun markRun(context: Context, key: String) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            .edit().putLong("last_$key", System.currentTimeMillis()).apply()
    }
}

object HiveBackgroundSync {
    fun cancel(context: Context) {
        runCatching { WorkManager.getInstance(context).cancelUniqueWork("hive-background-sync") }
    }

    fun schedule(context: Context) {
        val constraints = Constraints.Builder()
            .setRequiredNetworkType(NetworkType.CONNECTED)
            .build()
        val request = PeriodicWorkRequestBuilder<HiveSyncWorker>(15, TimeUnit.MINUTES)
            .setConstraints(constraints)
            .build()
        WorkManager.getInstance(context).enqueueUniquePeriodicWork(
            "hive-background-sync",
            ExistingPeriodicWorkPolicy.KEEP,
            request,
        )
    }
}

class HiveSyncWorker(
    context: Context,
    params: WorkerParameters,
) : CoroutineWorker(context, params) {

    override suspend fun doWork(): Result {
        val context = applicationContext
        if (!HiveSession.isLoggedIn(context)) return Result.success()
        val now = System.currentTimeMillis()
        var failed = false
        var authFailed = false

        // 后台没有 WebView，无法静默续期：失败时不 markRun（否则失败也消耗同步间隔、
        // 表现为“同步了但没数据”），有限次重试后通知用户打开应用重新登录。
        val mailMinutes = HiveSyncPrefs.mailInterval(context)
        if (mailMinutes > 0 && elapsed(context, "mail", now, mailMinutes)) {
            val result = runCatching {
                val mail = MailApi(context)
                if (mail.account() != null) mail.inbox("INBOX", limit = 20)
            }
            if (result.isSuccess) {
                HiveSyncPrefs.markRun(context, "mail")
            } else {
                failed = true
                if (result.exceptionOrNull() is CampusAuthException) authFailed = true
            }
        }

        val canvasMinutes = HiveSyncPrefs.canvasInterval(context)
        if (canvasMinutes > 0 && elapsed(context, "canvas", now, canvasMinutes)) {
            var canvasOk = true
            val canvasResult = runCatching {
                val canvas = CanvasApi(context)
                if (canvas.usable()) {
                    val courses = canvas.courses()
                    courses.take(20).forEach { course ->
                        runCatching { canvas.files(course.id) }
                    }
                }
            }
            if (canvasResult.isFailure) {
                canvasOk = false
                if (canvasResult.exceptionOrNull() is CampusAuthException) authFailed = true
            }
            val calendarResult = runCatching {
                val nowTime = LocalDateTime.now()
                SchoolCalendarApi(context).events(
                    nowTime.minusDays(7).toLocalDate().atStartOfDay(),
                    nowTime.plusDays(60),
                )
            }
            if (calendarResult.isFailure &&
                calendarResult.exceptionOrNull() is CampusAuthException
            ) {
                authFailed = true
            }
            if (canvasOk && calendarResult.isSuccess) {
                HiveSyncPrefs.markRun(context, "canvas")
            } else {
                failed = true
            }
        }
        if (!failed) return Result.success()
        if (runAttemptCount < 3) return Result.retry()
        if (authFailed) {
            HiveNotifications.notify(
                context,
                "hive-auth-expired".hashCode() and 0x7FFFFFF,
                "登录已失效",
                "后台同步无法续期，请打开应用重新登录 jAccount",
            )
        }
        return Result.success()
    }

    private fun elapsed(context: Context, key: String, now: Long, minutes: Int): Boolean =
        now - HiveSyncPrefs.lastRun(context, key) >= minutes * 60_000L
}
