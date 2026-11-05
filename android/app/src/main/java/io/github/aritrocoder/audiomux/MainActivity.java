package io.github.aritrocoder.audiomux;

import android.Manifest;
import android.app.Activity;
import android.app.AlertDialog;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.provider.Settings;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceRequest;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.TextView;

public final class MainActivity extends Activity {
    private WebView web;
    private boolean started;
    private String origin;

    @Override public void onCreate(Bundle state) {
        super.onCreate(state);
        if (Build.VERSION.SDK_INT >= 31 && checkSelfPermission(Manifest.permission.BLUETOOTH_CONNECT) != PackageManager.PERMISSION_GRANTED) {
            showPermissionHelp();
            requestPermissions(new String[]{Manifest.permission.BLUETOOTH_CONNECT}, 1);
        } else openDashboard();
    }

    private void showPermissionHelp() {
        LinearLayout layout = new LinearLayout(this);
        layout.setOrientation(LinearLayout.VERTICAL);
        layout.setPadding(32, 64, 32, 32);
        TextView text = new TextView(this);
        text.setText("Allow Nearby devices so audiomux can control your paired headphones. Pair your headset in Android’s Bluetooth settings first.");
        layout.addView(text);
        Button button = new Button(this);
        button.setText("Open app permissions");
        button.setOnClickListener(v -> startActivity(new Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:" + getPackageName()))));
        layout.addView(button);
        setContentView(layout);
    }

    @Override public void onRequestPermissionsResult(int request, String[] permissions, int[] results) {
        super.onRequestPermissionsResult(request, permissions, results);
        if (request == 1 && results.length > 0 && results[0] == PackageManager.PERMISSION_GRANTED) openDashboard();
    }

    @SuppressWarnings("SetJavaScriptEnabled")
    private void openDashboard() {
        if (started) return;
        NativeBridge.initialize(this);
        String url = NativeBridge.start(getFilesDir().getAbsolutePath());
        if (url == null || !url.startsWith("http://127.0.0.1:")) {
            new AlertDialog.Builder(this).setMessage(url == null ? "Could not start audiomux" : url).setPositiveButton("Close", (d, w) -> finish()).show();
            return;
        }
        Uri address = Uri.parse(url);
        origin = "http://127.0.0.1:" + address.getPort();
        web = new WebView(this);
        if (Build.VERSION.SDK_INT >= 30) web.setOnApplyWindowInsetsListener((view, insets) -> {
            var bars = insets.getInsets(android.view.WindowInsets.Type.systemBars() | android.view.WindowInsets.Type.displayCutout());
            view.setPadding(bars.left, bars.top, bars.right, bars.bottom);
            return insets;
        });
        web.getSettings().setJavaScriptEnabled(true);
        web.getSettings().setDomStorageEnabled(true);
        web.getSettings().setAllowFileAccess(false);
        web.getSettings().setAllowContentAccess(false);
        web.setWebChromeClient(new WebChromeClient());
        web.setWebViewClient(new WebViewClient() {
            @Override public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
                Uri target = request.getUrl();
                return !"http".equals(target.getScheme()) || !"127.0.0.1".equals(target.getHost()) || target.getPort() != address.getPort();
            }
            @Override public void onPageFinished(WebView view, String page) {
                if (!page.equals(origin + "/")) return;
                // Android runs while its screen is open; desktop sign-in/tray controls do not apply.
                web.evaluateJavascript("document.querySelector('#boot').closest('.opt').hidden=true;" +
                    "document.querySelector('label[for=autoRe] small').textContent='Reconnect while the app is open';" +
                    "document.querySelector('#themeTitle small').textContent='Follow your phone’s light or dark mode';", null);
            }
        });
        started = true;
        setContentView(web);
        web.loadUrl(url);
    }

    @Override public void onResume() {
        super.onResume();
        if (Build.VERSION.SDK_INT < 31 || checkSelfPermission(Manifest.permission.BLUETOOTH_CONNECT) == PackageManager.PERMISSION_GRANTED) {
            if (!started) openDashboard();
            if (started) { web.onResume(); NativeBridge.resume(); }
        }
    }

    @Override public void onStop() {
        if (started) { NativeBridge.pause(); web.onPause(); }
        super.onStop();
    }

    @Override public void onDestroy() {
        if (web != null) web.destroy();
        super.onDestroy();
    }
}
