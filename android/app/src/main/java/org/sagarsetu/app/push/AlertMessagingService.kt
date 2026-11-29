package org.sagarsetu.app.push

import android.Manifest
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage
import org.sagarsetu.app.MainActivity
import org.sagarsetu.app.R

/**
 * Receives verified-incident alerts. In the background, Android shows the
 * FCM notification block itself, on our "alerts" channel. In the foreground
 * it arrives here and we post the same notification. The tag is the alert ID,
 * so a duplicate delivery replaces the notification instead of stacking.
 */
class AlertMessagingService : FirebaseMessagingService() {
    override fun onNewToken(token: String) {
        PushRegistrar.onToken(applicationContext, token)
    }

    override fun onMessageReceived(message: RemoteMessage) {
        val alertId = message.data["alert_id"] ?: return
        val title = message.notification?.title ?: getString(R.string.alert_default_title)
        val body = message.notification?.body ?: ""
        show(applicationContext, alertId, message.data["severity"] ?: "warning", title, body)
    }

    companion object {
        const val CHANNEL = "alerts"

        /** High-importance channel: heads-up display and sound, even in Do Not Disturb if the user allows. */
        fun createChannel(context: Context) {
            if (Build.VERSION.SDK_INT < 26) return
            val nm = context.getSystemService(NotificationManager::class.java)
            val ch = NotificationChannel(CHANNEL, context.getString(R.string.alert_channel_name), NotificationManager.IMPORTANCE_HIGH).apply {
                description = context.getString(R.string.alert_channel_description)
                enableVibration(true)
            }
            nm.createNotificationChannel(ch)
        }

        fun show(context: Context, alertId: String, severity: String, title: String, body: String) {
            if (Build.VERSION.SDK_INT >= 33 &&
                ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
            ) {
                return
            }
            val open = PendingIntent.getActivity(
                context, 0, Intent(context, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                PendingIntent.FLAG_IMMUTABLE,
            )
            val n = NotificationCompat.Builder(context, CHANNEL)
                .setSmallIcon(android.R.drawable.stat_sys_warning)
                .setContentTitle(title)
                .setContentText(body)
                .setStyle(NotificationCompat.BigTextStyle().bigText(body))
                .setPriority(if (severity == "advisory") NotificationCompat.PRIORITY_DEFAULT else NotificationCompat.PRIORITY_MAX)
                .setCategory(NotificationCompat.CATEGORY_ALARM)
                .setContentIntent(open)
                .setAutoCancel(true)
                .build()
            NotificationManagerCompat.from(context).notify(alertId, 1, n)
        }
    }
}
