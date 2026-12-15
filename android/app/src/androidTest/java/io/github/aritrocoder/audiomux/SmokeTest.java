package io.github.aritrocoder.audiomux;

import android.app.Activity;
import android.app.Instrumentation;
import android.content.Intent;
import android.os.Bundle;
import java.net.HttpURLConnection;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import org.json.JSONObject;

// Runs on an emulator with no headset: exercise the actual JNI library, server,
// authentication, saved settings and Android WebView. Hardware is tested separately.
public final class SmokeTest extends Instrumentation {
    @Override public void onCreate(Bundle args) { super.onCreate(args); start(); }

    @Override public void onStart() {
        Bundle result = new Bundle();
        Activity activity = null;
        try {
            Intent intent = new Intent(getTargetContext(), MainActivity.class).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            activity = startActivitySync(intent);
            waitForIdleSync();
            String session = NativeBridge.start(getTargetContext().getFilesDir().getAbsolutePath());
            check(session.startsWith("http://127.0.0.1:"), "JNI start: " + session);
            String origin = session.substring(0, session.indexOf("/session/"));
            HttpURLConnection denied = request(origin + "/api/state", null);
            check(denied.getResponseCode() == 403, "unauthenticated API must be denied");
            denied.disconnect();
            HttpURLConnection login = request(session, null);
            check(login.getResponseCode() == 303, "session login must redirect");
            String cookie = login.getHeaderField("Set-Cookie").split(";", 2)[0];
            login.disconnect();
            HttpURLConnection dashboard = request(origin + "/", cookie);
            check(dashboard.getResponseCode() == 200, "dashboard must load");
            check(read(dashboard).contains("/api/state"), "dashboard asset must be embedded");
            HttpURLConnection command = request(origin + "/api/command", cookie);
            command.setRequestMethod("POST");
            command.setRequestProperty("Content-Type", "application/json");
            command.setDoOutput(true);
            try (var out = command.getOutputStream()) { out.write("{\"action\":\"theme\",\"theme\":\"dark\"}".getBytes(StandardCharsets.UTF_8)); }
            check(command.getResponseCode() == 200, "theme command must succeed");
            command.disconnect();
            HttpURLConnection state = request(origin + "/api/state", cookie);
            JSONObject snapshot = new JSONObject(read(state));
            check("dark".equals(snapshot.getString("theme")), "state must reflect command");
            check("disconnected".equals(snapshot.getString("status")), "no headset is connected");
            check(getTargetContext().getFileStreamPath(".audiomux.json").exists(), "settings saved in app-private storage");
            // Paired-device lookup calls Java from a Go worker thread, exercising
            // AttachCurrentThread and exception translation when Bluetooth is unavailable.
            HttpURLConnection paired = request(origin + "/api/paired", cookie);
            int code = paired.getResponseCode();
            check(code == 200 || code == 500, "paired devices must respond through JNI");
            if (code == 500) {
                String error;
                try (var input = paired.getErrorStream()) { error = new String(input.readAllBytes(), StandardCharsets.UTF_8); }
                check(error.contains("Turn on Bluetooth") || error.contains("no Bluetooth adapter"), "JNI must translate the Android Bluetooth exception: " + error);
            }
            paired.disconnect();
            check(!NativeBridge.busy(), "nothing should keep the app running in the background");
            NativeBridge.pause();
            NativeBridge.resume();
            result.putString("stream", "AudioMux Android smoke test passed: JNI, authenticated API, dashboard, settings, lifecycle.\n");
            finish(Activity.RESULT_OK, result);
        } catch (Throwable error) {
            result.putString("stream", "AudioMux Android smoke test failed: " + android.util.Log.getStackTraceString(error));
            finish(Activity.RESULT_CANCELED, result);
        } finally {
            if (activity != null) {
                Activity open = activity;
                runOnMainSync(open::finish);
            }
        }
    }

    private static HttpURLConnection request(String url, String cookie) throws Exception {
        HttpURLConnection connection = (HttpURLConnection) new URL(url).openConnection();
        connection.setInstanceFollowRedirects(false);
        connection.setConnectTimeout(10000);
        connection.setReadTimeout(10000);
        if (cookie != null) connection.setRequestProperty("Cookie", cookie);
        return connection;
    }

    private static String read(HttpURLConnection connection) throws Exception {
        try (var input = connection.getInputStream()) { return new String(input.readAllBytes(), StandardCharsets.UTF_8); }
        finally { connection.disconnect(); }
    }

    private static void check(boolean condition, String message) {
        if (!condition) throw new AssertionError(message);
    }
}
