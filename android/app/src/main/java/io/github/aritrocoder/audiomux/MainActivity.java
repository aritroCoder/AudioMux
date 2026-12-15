package io.github.aritrocoder.audiomux;

import android.Manifest;
import android.app.Activity;
import android.app.AlertDialog;
import android.app.PendingIntent;
import android.content.ActivityNotFoundException;
import android.content.Intent;
import android.content.pm.PackageInstaller;
import android.content.pm.PackageManager;
import android.content.res.Configuration;
import android.graphics.Color;
import android.graphics.Insets;
import android.media.MediaRouter2;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.provider.Settings;
import android.util.Log;
import android.view.View;
import android.view.ViewGroup;
import android.view.Window;
import android.view.WindowInsets;
import android.view.WindowInsetsController;
import android.webkit.JavascriptInterface;
import android.window.OnBackInvokedCallback;
import android.window.OnBackInvokedDispatcher;
import android.webkit.RenderProcessGoneDetail;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceRequest;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.TextView;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.util.Locale;

public final class MainActivity extends Activity {
    private static final String INSTALL_STATUS = "io.github.aritrocoder.audiomux.INSTALL_STATUS";
    private WebView web;
    private boolean started;
    private String origin;
    private String insetsScript = "";
    private boolean pageHasBack;
    private boolean askedNotifications;
    private Object backCallback; // an OnBackInvokedCallback, which only exists from Android 13

    @Override public void onCreate(Bundle state) {
        super.onCreate(state);
        // Android 15 always draws apps under the system bars. Do the same from Android 11, where the
        // insets API exists, so every version takes one path. Older versions keep opaque bars.
        if (Build.VERSION.SDK_INT >= 30) {
            getWindow().setDecorFitsSystemWindows(false);
            getWindow().setStatusBarColor(Color.TRANSPARENT);
            getWindow().setNavigationBarColor(Color.TRANSPARENT);
        }
        paintBars((getResources().getConfiguration().uiMode & Configuration.UI_MODE_NIGHT_MASK) == Configuration.UI_MODE_NIGHT_YES);
        if (Build.VERSION.SDK_INT >= 31 && checkSelfPermission(Manifest.permission.BLUETOOTH_CONNECT) != PackageManager.PERMISSION_GRANTED) {
            showPermissionHelp();
            requestPermissions(new String[]{Manifest.permission.BLUETOOTH_CONNECT}, 1);
        } else openDashboard();
    }

    private void showPermissionHelp() {
        LinearLayout layout = new LinearLayout(this);
        layout.setOrientation(LinearLayout.VERTICAL);
        padForBars(layout);
        TextView text = new TextView(this);
        text.setText(R.string.nearby_devices_help);
        layout.addView(text);
        Button button = new Button(this);
        button.setText(R.string.open_permissions);
        button.setOnClickListener(v -> startActivity(new Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:" + getPackageName()))));
        layout.addView(button);
        setContentView(layout);
    }

    @Override public void onRequestPermissionsResult(int request, String[] permissions, int[] results) {
        super.onRequestPermissionsResult(request, permissions, results);
        if (request == 1 && results.length > 0 && results[0] == PackageManager.PERMISSION_GRANTED) openDashboard();
    }

    // Back closes the dashboard's topmost dialog, menu or view (backStep in dashboard.html) and
    // leaves the app only from the headset view. The callback is registered only while the page
    // has a step, so leaving keeps the system's predictive back animation.
    private void setBackStep(boolean step) {
        if (pageHasBack == step) return;
        pageHasBack = step;
        if (Build.VERSION.SDK_INT < 33) return;
        if (backCallback == null) backCallback = (OnBackInvokedCallback) this::pageBack;
        if (step) getOnBackInvokedDispatcher().registerOnBackInvokedCallback(OnBackInvokedDispatcher.PRIORITY_DEFAULT, (OnBackInvokedCallback) backCallback);
        else getOnBackInvokedDispatcher().unregisterOnBackInvokedCallback((OnBackInvokedCallback) backCallback);
    }

    private void pageBack() {
        if (web != null) web.evaluateJavascript("backStep()?.()", null);
    }

    @SuppressWarnings("GestureBackNavigation") // Android 13 and newer use backCallback instead
    @Override public void onBackPressed() {
        if (pageHasBack) pageBack();
        else super.onBackPressed();
    }

    // Native screens keep their content clear of the bars and cutouts.
    private void padForBars(View view) {
        view.setPadding(32, 64, 32, 32);
        if (Build.VERSION.SDK_INT >= 30) view.setOnApplyWindowInsetsListener((v, insets) -> {
            Insets bars = insets.getInsets(WindowInsets.Type.systemBars() | WindowInsets.Type.displayCutout());
            v.setPadding(bars.left + 32, bars.top + 32, bars.right + 32, bars.bottom + 32);
            return insets;
        });
    }

    // Dark bar icons over the light dashboard, light ones over the dark dashboard. Before
    // Android 11 the bars stay opaque, so they also take the dashboard's --sand and --bg.
    private void paintBars(boolean dark) {
        Window window = getWindow();
        if (Build.VERSION.SDK_INT >= 30) {
            int light = WindowInsetsController.APPEARANCE_LIGHT_STATUS_BARS | WindowInsetsController.APPEARANCE_LIGHT_NAVIGATION_BARS;
            window.getDecorView().getWindowInsetsController().setSystemBarsAppearance(dark ? 0 : light, light);
            return;
        }
        window.setStatusBarColor(dark ? 0xFF181B29 : 0xFFD1C4B5);
        window.setNavigationBarColor(dark ? 0xFF121521 : 0xFFD9CFC2);
        View decor = window.getDecorView();
        int light = View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR | View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR;
        decor.setSystemUiVisibility(dark ? decor.getSystemUiVisibility() & ~light : decor.getSystemUiVisibility() | light);
    }

    private void chooseOutput() {
        try {
            if (Build.VERSION.SDK_INT >= 34 && MediaRouter2.getInstance(this).showSystemOutputSwitcher()) return;
            if (Build.VERSION.SDK_INT >= 29) {
                startActivity(new Intent(Settings.Panel.ACTION_VOLUME));
                return;
            }
        } catch (ActivityNotFoundException ignored) {
            // Manufacturers can replace or omit the standard volume panel.
        }
        startActivity(new Intent(Settings.ACTION_BLUETOOTH_SETTINGS));
    }

    // WebView cannot reuse a dead renderer. Keep native output selection
    // available and let the user retry without an automatic crash loop.
    private void showRecovery(WebView failed) {
        web = null;
        setBackStep(false);
        LinearLayout layout = new LinearLayout(this);
        layout.setOrientation(LinearLayout.VERTICAL);
        padForBars(layout);
        TextView text = new TextView(this);
        text.setText(R.string.webview_failed);
        layout.addView(text);
        Button retry = new Button(this);
        retry.setText(R.string.reload_dashboard);
        retry.setOnClickListener(v -> {
            started = false;
            openDashboard();
        });
        layout.addView(retry);
        Button output = new Button(this);
        output.setText(R.string.media_output);
        output.setOnClickListener(v -> chooseOutput());
        layout.addView(output);
        setContentView(layout);
        failed.destroy();
    }

    @SuppressWarnings("SetJavaScriptEnabled")
    private void openDashboard() {
        if (started) return;
        NativeBridge.initialize(this);
        String url = NativeBridge.start(getFilesDir().getAbsolutePath());
        if (url == null || !url.startsWith("http://127.0.0.1:")) {
            new AlertDialog.Builder(this).setMessage(url == null ? "Could not start AudioMux" : url).setPositiveButton("Close", (d, w) -> finish()).show();
            return;
        }
        Uri address = Uri.parse(url);
        origin = "http://127.0.0.1:" + address.getPort();
        web = new WebView(this);
        // A WebView ignores its own padding. The keyboard shrinks it through a margin instead, and
        // the dashboard pads itself for the bars and cutouts from --inset-*.
        if (Build.VERSION.SDK_INT >= 30) web.setOnApplyWindowInsetsListener((view, insets) -> {
            Insets ime = insets.getInsets(WindowInsets.Type.ime());
            Insets bars = insets.getInsets(WindowInsets.Type.systemBars() | WindowInsets.Type.displayCutout());
            var margins = (ViewGroup.MarginLayoutParams) view.getLayoutParams();
            if (margins.bottomMargin != ime.bottom) {
                margins.bottomMargin = ime.bottom;
                view.setLayoutParams(margins);
            }
            float dp = getResources().getDisplayMetrics().density;
            insetsScript = String.format(Locale.ROOT,
                "for (const [side, px] of Object.entries({top: %f, right: %f, bottom: %f, left: %f})) document.documentElement.style.setProperty('--inset-' + side, px + 'px');",
                bars.top / dp, bars.right / dp, Math.max(0, bars.bottom - ime.bottom) / dp, bars.left / dp);
            ((WebView) view).evaluateJavascript(insetsScript, null);
            return insets;
        });
        web.addJavascriptInterface(new Object() {
            @JavascriptInterface public void dark(boolean dark) { runOnUiThread(() -> paintBars(dark)); }
            @JavascriptInterface public void back(boolean step) { runOnUiThread(() -> setBackStep(step)); }
            @JavascriptInterface public void install() { runOnUiThread(() -> installUpdate()); }
        }, "AudioMuxAndroid");
        web.getSettings().setJavaScriptEnabled(true);
        web.getSettings().setDomStorageEnabled(true);
        web.getSettings().setAllowFileAccess(false);
        web.getSettings().setAllowContentAccess(false);
        web.setWebChromeClient(new WebChromeClient());
        web.setWebViewClient(new WebViewClient() {
            @Override public boolean onRenderProcessGone(WebView view, RenderProcessGoneDetail detail) {
                if (view == web && !isDestroyed()) showRecovery(view);
                return true;
            }
            @Override public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
                Uri target = request.getUrl();
                if (request.isForMainFrame() && request.hasGesture() && "audiomux://media-output".equals(target.toString())) {
                    chooseOutput();
                    return true;
                }
                return !"http".equals(target.getScheme()) || !"127.0.0.1".equals(target.getHost()) || target.getPort() != address.getPort();
            }
            @Override public void onPageStarted(WebView view, String page, android.graphics.Bitmap favicon) {
                if (view == web) setBackStep(false);
            }
            @Override public void onPageFinished(WebView view, String page) {
                if (view != web || !page.equals(origin + "/")) return;
                // The page loads after the first insets arrive, and the user can switch themes in it.
                // Dialogs, menus and the groups view show and hide through these attributes.
                web.evaluateJavascript(insetsScript + "{ const paint = () => AudioMuxAndroid.dark(document.documentElement.classList.contains('dark'));" +
                    " new MutationObserver(paint).observe(document.documentElement, {attributeFilter: ['class']}); paint();" +
                    " let last; const back = () => { const step = !!backStep(); if (step !== last) AudioMuxAndroid.back(last = step); };" +
                    " new MutationObserver(back).observe(document.body, {subtree: true, attributeFilter: ['open', 'hidden']}); back(); }", null);
                // Desktop sign-in/tray controls do not apply.
                web.evaluateJavascript("document.querySelector('#androidOutput').hidden=false;" +
                    "document.querySelector('#boot').closest('.opt').hidden=true;" +
                    "document.querySelector('#themeTitle small').textContent='Follow your phone’s light or dark mode';" +
                    "typeof poll === 'function' && !document.querySelector('#androidOutput').hidden",
                    ready -> {
                        if (view == web && "true".equals(ready)) Log.i("AudioMux", "Dashboard ready");
                    });
            }
        });
        started = true;
        setContentView(web);
        web.loadUrl(url);
    }

    // Go has downloaded the APK and checked it against the release's digest. Android's installer
    // asks the user to confirm, and to allow installs from AudioMux the first time.
    private void installUpdate() {
        File[] apks = new File(getFilesDir(), "audiomux-update").listFiles((dir, name) -> name.endsWith(".apk"));
        if (apks == null || apks.length == 0) return;
        PackageInstaller installer = getPackageManager().getPackageInstaller();
        try {
            int id = installer.createSession(new PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL));
            try (PackageInstaller.Session session = installer.openSession(id)) {
                try (InputStream in = new FileInputStream(apks[0]); OutputStream out = session.openWrite("update.apk", 0, apks[0].length())) {
                    byte[] buffer = new byte[65536];
                    for (int n; (n = in.read(buffer)) > 0; ) out.write(buffer, 0, n);
                    session.fsync(out);
                }
                Intent status = new Intent(this, MainActivity.class).setAction(INSTALL_STATUS).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP);
                int mutable = Build.VERSION.SDK_INT >= 31 ? PendingIntent.FLAG_MUTABLE : 0; // the installer adds its result
                session.commit(PendingIntent.getActivity(this, 0, status, PendingIntent.FLAG_UPDATE_CURRENT | mutable).getIntentSender());
            }
        } catch (IOException | RuntimeException e) {
            Log.w("AudioMux", "Couldn't start the update", e);
            updateFailed();
        }
    }

    private void updateFailed() {
        if (web != null) web.evaluateJavascript("toast('The update wasn’t installed.', true)", null);
    }

    @SuppressWarnings("deprecation") // getParcelableExtra(String, Class) needs Android 13
    @Override protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        if (!INSTALL_STATUS.equals(intent.getAction())) return;
        int status = intent.getIntExtra(PackageInstaller.EXTRA_STATUS, PackageInstaller.STATUS_FAILURE);
        if (status == PackageInstaller.STATUS_PENDING_USER_ACTION) {
            Intent confirm = intent.getParcelableExtra(Intent.EXTRA_INTENT);
            if (confirm != null) startActivity(confirm);
        } else if (status != PackageInstaller.STATUS_SUCCESS) updateFailed();
    }

    @Override public void onResume() {
        super.onResume();
        AudioMuxService.hide(this);
        if (Build.VERSION.SDK_INT < 31 || checkSelfPermission(Manifest.permission.BLUETOOTH_CONNECT) == PackageManager.PERMISSION_GRANTED) {
            if (!started) openDashboard();
            if (web != null) {
                web.onResume();
                web.resumeTimers();
            }
            if (started) NativeBridge.resume(); // after Quit or a refused service
            // The service's notification, with its Quit action, needs this from Android 13.
            if (started && Build.VERSION.SDK_INT >= 33 && !askedNotifications
                    && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
                askedNotifications = true;
                requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 2);
            }
        }
    }

    // A headset link or Bluetooth group keeps running in AudioMuxService until Quit. Rotation and
    // theme changes recreate the activity and keep everything running.
    @Override public void onStop() {
        if (started && !isChangingConfigurations() && NativeBridge.busy() && !AudioMuxService.start(this)) NativeBridge.pause();
        if (web != null) {
            web.onPause();
            web.pauseTimers();
        }
        super.onStop();
    }

    @Override public void onDestroy() {
        if (web != null) web.destroy();
        super.onDestroy();
    }
}
