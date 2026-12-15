package io.github.aritrocoder.audiomux;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.graphics.drawable.Icon;
import android.os.Build;
import android.os.IBinder;

// Keeps the Go backend's Bluetooth group and headset link running while the dashboard is in
// the background. It runs from the activity's onStop until its next onResume, or until Quit.
public final class AudioMuxService extends Service {
    private static final String CHANNEL = "running", HIDE = "hide", QUIT = "quit";
    private static boolean requested; // main thread only

    // Android 12+ allows this only just after the activity leaves the screen.
    static boolean start(Context context) {
        try {
            context.startForegroundService(new Intent(context, AudioMuxService.class));
            return requested = true;
        } catch (IllegalStateException | SecurityException e) {
            return false;
        }
    }

    // Goes through the service's queue: stopping it before startForeground runs crashes the app.
    static void hide(Context context) {
        if (!requested) return;
        requested = false;
        context.startService(new Intent(context, AudioMuxService.class).setAction(HIDE));
    }

    @Override public int onStartCommand(Intent intent, int flags, int id) {
        String action = intent == null ? null : intent.getAction();
        if (action == null) {
            try {
                if (Build.VERSION.SDK_INT >= 29) startForeground(1, notification(), ServiceInfo.FOREGROUND_SERVICE_TYPE_CONNECTED_DEVICE);
                else startForeground(1, notification());
                return START_NOT_STICKY;
            } catch (RuntimeException e) {
                action = QUIT;
            }
        }
        if (QUIT.equals(action)) {
            requested = false;
            NativeBridge.pause();
        }
        stopSelf(id); // ignored if the activity left the screen again in the meantime
        return START_NOT_STICKY;
    }

    @Override public IBinder onBind(Intent intent) { return null; }

    private Notification notification() {
        getSystemService(NotificationManager.class).createNotificationChannel(
            new NotificationChannel(CHANNEL, getString(R.string.running_channel), NotificationManager.IMPORTANCE_LOW));
        Intent open = new Intent(this, MainActivity.class).setAction(Intent.ACTION_MAIN)
            .addCategory(Intent.CATEGORY_LAUNCHER).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
        PendingIntent quit = PendingIntent.getService(this, 0, new Intent(this, AudioMuxService.class).setAction(QUIT), PendingIntent.FLAG_IMMUTABLE);
        return new Notification.Builder(this, CHANNEL)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(getString(R.string.running_title))
            .setContentText(getString(R.string.running_text))
            .setContentIntent(PendingIntent.getActivity(this, 0, open, PendingIntent.FLAG_IMMUTABLE))
            .addAction(new Notification.Action.Builder(Icon.createWithResource(this, R.drawable.ic_notification), getString(R.string.quit), quit).build())
            .setCategory(Notification.CATEGORY_SERVICE)
            .setOngoing(true)
            .setShowWhen(false)
            .build();
    }
}
