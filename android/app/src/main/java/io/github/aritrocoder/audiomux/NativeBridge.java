package io.github.aritrocoder.audiomux;

import android.annotation.SuppressLint;
import android.bluetooth.BluetoothAdapter;
import android.bluetooth.BluetoothDevice;
import android.bluetooth.BluetoothManager;
import android.bluetooth.BluetoothProfile;
import android.bluetooth.BluetoothSocket;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.os.Build;
import android.os.ParcelUuid;
import org.json.JSONArray;
import org.json.JSONObject;
import java.io.IOException;
import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.util.Arrays;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

// Called by Go on worker threads. A socket is closed concurrently with its
// blocking read so Disconnect, Quit and adapter shutdown unblock it.
@SuppressLint("MissingPermission")
public final class NativeBridge {
    static { System.loadLibrary("audiomux"); }
    private static BluetoothAdapter adapter;
    private static boolean initialized;
    private static final AtomicInteger nextId = new AtomicInteger();
    private static final ConcurrentHashMap<Integer, BluetoothSocket> sockets = new ConcurrentHashMap<>();
    private static final Set<String> connected = ConcurrentHashMap.newKeySet();
    private static final ScheduledExecutorService timeouts = Executors.newSingleThreadScheduledExecutor();
    private static final UUID SONY = UUID.fromString("956c7b26-d49a-4ba8-b03f-b17d393cb6e2");
    private static final UUID BUDS = UUID.fromString("2e73a4ad-332d-41fc-90e2-16bef06523f2");
    private static final byte[] EMPTY = new byte[0];

    static synchronized void initialize(Context context) {
        if (initialized) return;
        context = context.getApplicationContext();
        BluetoothManager manager = context.getSystemService(BluetoothManager.class);
        adapter = manager == null ? null : manager.getAdapter();
        IntentFilter filter = new IntentFilter(BluetoothDevice.ACTION_ACL_CONNECTED);
        filter.addAction(BluetoothDevice.ACTION_ACL_DISCONNECTED);
        filter.addAction(BluetoothAdapter.ACTION_STATE_CHANGED);
        BroadcastReceiver receiver = new BroadcastReceiver() {
            @Override public void onReceive(Context context, Intent intent) {
                if (BluetoothAdapter.ACTION_STATE_CHANGED.equals(intent.getAction())) {
                    if (intent.getIntExtra(BluetoothAdapter.EXTRA_STATE, -1) != BluetoothAdapter.STATE_ON) connected.clear();
                    return;
                }
                BluetoothDevice device = intent.getParcelableExtra(BluetoothDevice.EXTRA_DEVICE);
                if (device == null) return;
                if (BluetoothDevice.ACTION_ACL_CONNECTED.equals(intent.getAction())) connected.add(device.getAddress());
                else connected.remove(device.getAddress());
            }
        };
        if (Build.VERSION.SDK_INT >= 33) context.registerReceiver(receiver, filter, Context.RECEIVER_EXPORTED);
        else context.registerReceiver(receiver, filter);
        // ACL broadcasts miss links made before this process started. Go only dials headsets
        // the phone is linked to, so seed those from the audio profiles.
        if (adapter != null) {
            BluetoothProfile.ServiceListener seed = new BluetoothProfile.ServiceListener() {
                @Override public void onServiceConnected(int profile, BluetoothProfile proxy) {
                    try {
                        for (BluetoothDevice device : proxy.getConnectedDevices()) connected.add(device.getAddress());
                    } catch (SecurityException ignored) {
                    } finally { adapter.closeProfileProxy(profile, proxy); }
                }
                @Override public void onServiceDisconnected(int profile) { }
            };
            adapter.getProfileProxy(context, seed, BluetoothProfile.A2DP);
            adapter.getProfileProxy(context, seed, BluetoothProfile.HEADSET);
        }
        initialized = true;
    }

    static synchronized native String start(String filesDir);
    static native void pause();
    static native void resume();
    static native boolean busy();

    private static void requireBluetooth() throws IOException {
        if (adapter == null) throw new IOException("This device has no Bluetooth adapter");
        if (!adapter.isEnabled()) throw new IOException("Turn on Bluetooth in system settings, then refresh the headset list");
    }

    public static byte[] dispatch(int op, int id, byte[] data) throws Exception {
        switch (op) {
            case 1: {
                requireBluetooth();
                JSONArray list = new JSONArray();
                for (BluetoothDevice device : adapter.getBondedDevices()) {
                    int major = device.getBluetoothClass() == null ? 0 : device.getBluetoothClass().getMajorDeviceClass();
                    if (major != 0 && major != 0x400) continue;
                    String kind = "";
                    ParcelUuid[] uuids = device.getUuids();
                    if (uuids != null) for (ParcelUuid uuid : uuids) {
                        if (uuid.getUuid().equals(SONY)) { kind = "sony"; break; }
                        if (uuid.getUuid().equals(BUDS)) kind = "galaxy";
                    }
                    JSONObject item = new JSONObject();
                    item.put("address", device.getAddress());
                    item.put("name", device.getName() == null ? device.getAddress() : device.getName());
                    item.put("kind", kind);
                    // ACL broadcasts only describe changes since this process started;
                    // report unknown rather than incorrectly marking existing links down.
                    item.put("connected", connected.contains(device.getAddress()) ? true : JSONObject.NULL);
                    list.put(item);
                }
                return list.toString().getBytes(StandardCharsets.UTF_8);
            }
            case 2: {
                requireBluetooth();
                JSONObject request = new JSONObject(new String(data, StandardCharsets.UTF_8));
                BluetoothDevice device = adapter.getRemoteDevice(request.getString("address"));
                BluetoothSocket socket = device.createRfcommSocketToServiceRecord(UUID.fromString(request.getString("uuid")));
                var timeout = timeouts.schedule(() -> {
                    try { socket.close(); } catch (IOException ignored) { }
                }, 15, TimeUnit.SECONDS);
                try {
                    socket.connect();
                    int socketId = nextId.incrementAndGet();
                    sockets.put(socketId, socket);
                    return ByteBuffer.allocate(4).putInt(socketId).array();
                } catch (Exception error) {
                    try { socket.close(); } catch (IOException ignored) { }
                    throw error;
                } finally { timeout.cancel(false); }
            }
            case 3: {
                BluetoothSocket socket = sockets.get(id);
                if (socket == null) throw new IOException("Bluetooth socket closed");
                int size = Math.min(4096, ByteBuffer.wrap(data).getInt());
                byte[] buffer = new byte[size];
                int count = socket.getInputStream().read(buffer);
                return count < 0 ? EMPTY : Arrays.copyOf(buffer, count);
            }
            case 4: {
                BluetoothSocket socket = sockets.get(id);
                if (socket == null) throw new IOException("Bluetooth socket closed");
                socket.getOutputStream().write(data);
                return EMPTY;
            }
            case 5: {
                BluetoothSocket socket = sockets.remove(id);
                if (socket != null) socket.close();
                return EMPTY;
            }
            case 6:
                return Boolean.toString(connected.contains(new String(data, StandardCharsets.UTF_8))).getBytes(StandardCharsets.UTF_8);
            default: throw new IOException("Unknown Bluetooth operation");
        }
    }
}
