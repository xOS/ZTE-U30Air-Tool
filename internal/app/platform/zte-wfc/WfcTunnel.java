package dev.zte.u30air;

import android.content.Context;
import android.content.ContextWrapper;
import android.content.BroadcastReceiver;
import android.content.Intent;
import android.content.IntentFilter;
import android.os.Handler;
import android.os.HandlerThread;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
import java.util.HashMap;
import java.util.Map;
import android.net.ConnectivityManager;
import android.net.LinkProperties;
import android.net.IpSecManager;
import android.net.IpSecTransform;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.net.eap.EapSessionConfig;
import android.net.ipsec.ike.ChildSaProposal;
import android.net.ipsec.ike.ChildSessionCallback;
import android.net.ipsec.ike.ChildSessionConfiguration;
import android.net.ipsec.ike.IkeFqdnIdentification;
import android.net.ipsec.ike.IkeIdentification;
import android.net.ipsec.ike.IkeKeyIdIdentification;
import android.net.ipsec.ike.IkeRfc822AddrIdentification;
import android.net.ipsec.ike.IkeSaProposal;
import android.net.ipsec.ike.IkeSession;
import android.net.ipsec.ike.IkeSessionCallback;
import android.net.ipsec.ike.IkeSessionConfiguration;
import android.net.ipsec.ike.IkeSessionParams;
import android.net.ipsec.ike.TunnelModeChildSessionParams;
import android.net.ipsec.ike.exceptions.IkeException;
import android.net.ipsec.ike.exceptions.IkeProtocolException;
import android.os.Looper;
import android.os.PersistableBundle;
import android.system.OsConstants;
import android.telephony.CarrierConfigManager;
import android.telephony.SubscriptionInfo;
import android.telephony.SubscriptionManager;
import android.telephony.TelephonyManager;
import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.net.InetAddress;
import java.nio.charset.StandardCharsets;
import java.util.Locale;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;

public final class WfcTunnel {
    private static String stage = "startup";

    public static void main(String[] args) {
        int status = 1;
        try {
            int slot = Integer.parseInt(args[0]);
            int subscription = Integer.parseInt(args[1]);
            if (args.length != 2 || slot < 0 || slot > 1 || subscription < 0) {
                throw new IllegalArgumentException();
            }
            status = probe(slot, subscription);
        } catch (Throwable error) {
            // The web console must never receive SIM identifiers or internal addresses.
            System.out.println("error " + stage + " " + error.getClass().getSimpleName());
        }
        System.exit(status);
    }

    static Context systemContext() throws Exception {
        Class<?> telephonyInit = Class.forName("android.telephony.TelephonyFrameworkInitializer");
        if (telephonyInit.getMethod("getTelephonyServiceManager").invoke(null) == null) {
            Class<?> service = Class.forName("android.os.TelephonyServiceManager");
            telephonyInit.getMethod("setTelephonyServiceManager", service)
                .invoke(null, service.getDeclaredConstructor().newInstance());
        }
        Looper.prepareMainLooper();
        Class<?> activity = Class.forName("android.app.ActivityThread");
        Object thread = activity.getMethod("systemMain").invoke(null);
        return (Context) activity.getMethod("getSystemContext").invoke(thread);
    }

    private static int probe(int slot, int subscription) throws Exception {
        Context context = systemContext();

        stage = "subscription";
        SubscriptionManager subscriptions = context.getSystemService(SubscriptionManager.class);
        SubscriptionInfo sim = subscriptions.getActiveSubscriptionInfoForSimSlotIndex(slot);
        if (sim == null || sim.getSubscriptionId() != subscription) throw new IllegalStateException();
        int subId = sim.getSubscriptionId();
        TelephonyManager phone = context.getSystemService(TelephonyManager.class).createForSubscriptionId(subId);
        String imsi = phone.getSubscriberId();
        String plmn = phone.getSimOperator();
        if (imsi == null || !imsi.matches("[0-9]{5,15}") || plmn == null || !plmn.matches("[0-9]{5,6}")) {
            throw new IllegalStateException();
        }
        System.out.println("sim-ready");
        String mcc = plmn.substring(0, 3);
        String mnc = String.format(Locale.ROOT, "%03d", Integer.parseInt(plmn.substring(3)));
        String realm = "mnc" + mnc + ".mcc" + mcc;
        String nai = "0" + imsi + "@nai.epc." + realm + ".3gppnetwork.org";
        PersistableBundle config = context.getSystemService(CarrierConfigManager.class).getConfigForSubId(subId);
        if (config == null) throw new IllegalStateException();
        String gateway = gateway(config, phone.isNetworkRoaming(), realm);

        stage = "wifi";
        ConnectivityManager connectivity = context.getSystemService(ConnectivityManager.class);
        Network wifi = null;
        for (Network network : connectivity.getAllNetworks()) {
            NetworkCapabilities capabilities = connectivity.getNetworkCapabilities(network);
            LinkProperties link = connectivity.getLinkProperties(network);
            if (capabilities != null && capabilities.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) &&
                    link != null && "wlan0".equals(link.getInterfaceName())) {
                wifi = network;
                break;
            }
        }
        if (wifi == null) throw new IllegalStateException();
        final InetAddress peer = resolveGateway(wifi, gateway);
        System.out.println("wifi-ready");

        stage = "proposal";
        IkeSaProposal.Builder ikeProposal = new IkeSaProposal.Builder();
        ChildSaProposal.Builder childProposal = new ChildSaProposal.Builder();
        for (int keyLength : new int[]{128, 192, 256}) {
            ikeProposal.addEncryptionAlgorithm(12, keyLength);
            childProposal.addEncryptionAlgorithm(12, keyLength);
        }
        for (int prf : new int[]{5, 2, 4, 6, 7}) ikeProposal.addPseudorandomFunction(prf);
        // Android 13 accepts the full observed carrier set. IPsec Child SAs
        // are handled by Android and the kernel.
        for (int integrity : new int[]{12, 5, 2, 13, 14}) {
            ikeProposal.addIntegrityAlgorithm(integrity);
            childProposal.addIntegrityAlgorithm(integrity);
        }
        ikeProposal.addDhGroup(14);

        int authMethod = config.getInt("iwlan.epdg_authentication_method_int", -1);
        if (authMethod != 0 && authMethod != 1) throw new IllegalStateException();
        boolean eapOnly = authMethod == 0;
        EapSessionConfig eap = new EapSessionConfig.Builder().setEapAkaConfig(subId, TelephonyManager.APPTYPE_USIM)
            .setEapIdentity(nai.getBytes(StandardCharsets.US_ASCII)).build();
        IkeSessionParams.Builder ike = new IkeSessionParams.Builder(context)
            .setNetwork(wifi).setServerHostname(peer.getHostAddress())
            .setLocalIdentification(identity(config.getInt("iwlan.ike_local_id_type_int", 3), nai))
            .setRemoteIdentification(eapOnly ? identity(config.getInt("iwlan.ike_remote_id_type_int", 2), "ims")
                                            : new IkeFqdnIdentification(gateway))
            .setAuthEap(null, eap).addIkeSaProposal(ikeProposal.build())
            .addPcscfServerRequest(OsConstants.AF_INET).addPcscfServerRequest(OsConstants.AF_INET6)
            .setRetransmissionTimeoutsMillis(new int[]{750, 1500, 3000, 5000});
        if (eapOnly) {
            ike.addIkeOption(IkeSessionParams.IKE_OPTION_EAP_ONLY_AUTH)
                .addIkeOption(IkeSessionParams.IKE_OPTION_ACCEPT_ANY_REMOTE_ID);
        }
        TunnelModeChildSessionParams child = new TunnelModeChildSessionParams.Builder()
            .addChildSaProposal(childProposal.build())
            .addInternalAddressRequest(OsConstants.AF_INET).addInternalAddressRequest(OsConstants.AF_INET6)
            .addInternalDnsServerRequest(OsConstants.AF_INET).addInternalDnsServerRequest(OsConstants.AF_INET6).build();

        stage = "session";
        CountDownLatch done = new CountDownLatch(1);
        CountDownLatch closed = new CountDownLatch(1);
        CountDownLatch transformsReady = new CountDownLatch(2);
        IkeSessionConfiguration[] ikeConfig = new IkeSessionConfiguration[1];
        ChildSessionConfiguration[] childConfig = new ChildSessionConfiguration[1];
        IpSecTransform[] transforms = new IpSecTransform[2];
        ExecutorService callbacks = Executors.newSingleThreadExecutor();
        try (ShellContext shell = new ShellContext(context)) {
            IkeSession session = new IkeSession(shell, ike.build(), child, callbacks, new IkeSessionCallback() {
                public void onOpened(IkeSessionConfiguration result) {
                    ikeConfig[0] = result;
                    System.out.println("ike-open " + result.getPcscfServers().size());
                }
                public void onClosed() { closed.countDown(); done.countDown(); }
                public void onClosedWithException(IkeException error) {
                    showError("ike", error);
                    onClosed();
                }
            }, new ChildSessionCallback() {
                public void onOpened(ChildSessionConfiguration result) {
                    childConfig[0] = result;
                    System.out.println("child-open " + result.getInternalAddresses().size() +
                        " " + result.getInternalDnsServers().size());
                    done.countDown();
                }
                public void onClosed() { }
                public void onClosedWithException(IkeException error) {
                    showError("child", error);
                    done.countDown();
                }
                public void onIpSecTransformCreated(IpSecTransform transform, int direction) {
                    if (transforms[direction] == null) {
                        transforms[direction] = transform;
                        transformsReady.countDown();
                    }
                }
                public void onIpSecTransformDeleted(IpSecTransform transform, int direction) { }
            });
            try {
                if (!done.await(20, TimeUnit.SECONDS)) {
                    System.out.println("timeout");
                    return 1;
                }
                if (ikeConfig[0] == null || childConfig[0] == null || childConfig[0].getInternalAddresses().isEmpty()) return 1;
                if (!ikeConfig[0].getPcscfServers().isEmpty()) {
                    stage = "ipsec-interface";
                    if (!transformsReady.await(2, TimeUnit.SECONDS)) throw new IllegalStateException();
                    checkIMS(context, phone, imsi, realm, ikeConfig[0], childConfig[0], transforms);
                }
                return 0;
            } finally {
                session.close();
                if (!closed.await(3, TimeUnit.SECONDS)) session.kill();
            }
        } finally {
            callbacks.shutdownNow();
        }
    }

    private static void checkIMS(Context context, TelephonyManager phone, String imsi, String realm,
                                 IkeSessionConfiguration ike, ChildSessionConfiguration child,
                                 IpSecTransform[] transforms) throws Exception {
        IpSecManager ipsec = context.getSystemService(IpSecManager.class);
        var link = ike.getIkeSessionConnectionInfo();
        try (var tunnel = ipsec.createIpSecTunnelInterface(link.getLocalAddress(), link.getRemoteAddress(), link.getNetwork())) {
            ipsec.applyTunnelModeTransform(tunnel, IpSecManager.DIRECTION_IN, transforms[IpSecManager.DIRECTION_IN]);
            ipsec.applyTunnelModeTransform(tunnel, IpSecManager.DIRECTION_OUT, transforms[IpSecManager.DIRECTION_OUT]);
            for (var address : child.getInternalAddresses()) {
                tunnel.addAddress(address.getAddress(), address.getPrefixLength());
                System.out.println("local " + address.getAddress().getHostAddress());
            }
            for (var address : ike.getPcscfServers()) System.out.println("pcscf " + address.getHostAddress());
            System.out.println("interface " + tunnel.getInterfaceName());
            // The console either closes the pipe after its SIP reachability check,
            // or opens an isolated route and asks to verify a temporary binding.
            String command = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.US_ASCII)).readLine();
            if (command != null && command.startsWith("register ")) {
                InetAddress peer = android.net.InetAddresses.parseNumericAddress(command.substring("register ".length()));
                for (var proxy : ike.getPcscfServers()) {
                    if (!proxy.equals(peer)) continue;
                    for (var address : child.getInternalAddresses()) {
                        if (address.getAddress().getAddress().length != proxy.getAddress().length) continue;
                        try {
                            WfcIms.verifyRegistration(context, phone, imsi, realm, address.getAddress(), proxy);
                        } catch (java.net.SocketTimeoutException timeout) {
                            System.out.println("ims-timeout");
                        } catch (Exception failure) {
                            System.out.println("ims-error");
                        } finally {
                            System.out.println("ims-finished");
                        }
                        return;
                    }
                }
                System.out.println("ims-finished");
            }
        }
    }

    static String gateway(PersistableBundle config, boolean roaming, String realm) {
        String standard = "epdg.epc." + realm + ".pub.3gppnetwork.org";
        String configured = staticGateway(config, roaming);
        int[] priority = config.getIntArray("iwlan.epdg_address_priority_int_array");
        if (priority != null) {
            for (int method : priority) {
                if (method == 1) return standard;
                if (method == 0 && !configured.isEmpty()) return configured;
            }
        }
        return standard;
    }

    private static String staticGateway(PersistableBundle config, boolean roaming) {
        String configured = roaming ? config.getString("iwlan.epdg_static_address_roaming_string", "") : "";
        if (configured.isEmpty()) configured = config.getString("iwlan.epdg_static_address_string", "");
        return configured;
    }

    private static InetAddress resolveGateway(Network network, String gateway) throws java.net.UnknownHostException {
        for (InetAddress candidate : network.getAllByName(gateway)) {
            if (!candidate.isAnyLocalAddress() && !candidate.isLoopbackAddress() &&
                    !candidate.isMulticastAddress() && !candidate.isLinkLocalAddress()) {
                return candidate;
            }
        }
        throw new java.net.UnknownHostException();
    }

    // app_process is a command-line client. Register the IKE alarm receiver
    // through ActivityManager's client-without-application-thread entry point.
    private static final class ShellContext extends ContextWrapper implements AutoCloseable {
        private final HandlerThread events = new HandlerThread("zte-wfc-events");
        private final Map<BroadcastReceiver, Object[]> receivers = new HashMap<>();
        private final Object activity;
        private final Method register;
        private final Method unregister;
        private final Constructor<?> dispatch;
        private final Method transport;

        ShellContext(Context base) throws ReflectiveOperationException {
            super(base);
            Class<?> token = Class.forName("android.app.IApplicationThread");
            Class<?> callback = Class.forName("android.content.IIntentReceiver");
            Class<?> am = Class.forName("android.app.IActivityManager");
            activity = Class.forName("android.app.ActivityManager").getMethod("getService").invoke(null);
            register = am.getMethod("registerReceiverWithFeature", token, String.class, String.class,
                String.class, callback, IntentFilter.class, String.class, int.class, int.class);
            unregister = am.getMethod("unregisterReceiver", callback);
            Class<?> dispatcher = Class.forName("android.app.LoadedApk$ReceiverDispatcher");
            dispatch = dispatcher.getDeclaredConstructor(BroadcastReceiver.class, Context.class,
                Handler.class, Class.forName("android.app.Instrumentation"), boolean.class);
            dispatch.setAccessible(true);
            transport = dispatcher.getDeclaredMethod("getIIntentReceiver");
            transport.setAccessible(true);
            events.start();
        }

        @Override public Intent registerReceiver(BroadcastReceiver receiver, IntentFilter filter) {
            return registerReceiver(receiver, filter, null, null, 0);
        }

        @Override public Intent registerReceiver(BroadcastReceiver receiver, IntentFilter filter, int flags) {
            return registerReceiver(receiver, filter, null, null, flags);
        }

        @Override public Intent registerReceiver(BroadcastReceiver receiver, IntentFilter filter, String permission, Handler handler) {
            return registerReceiver(receiver, filter, permission, handler, 0);
        }

        @Override public synchronized Intent registerReceiver(BroadcastReceiver receiver, IntentFilter filter,
                String permission, Handler handler, int flags) {
            try {
                Object dispatcher = dispatch.newInstance(receiver, this,
                    handler != null ? handler : new Handler(events.getLooper()), null, true);
                Object callback = transport.invoke(dispatcher);
                Intent sticky = (Intent) register.invoke(activity, null, getPackageName(), getAttributionTag(),
                    receiver.getClass().getName(), callback, filter, permission, 0, flags);
                receivers.put(receiver, new Object[]{dispatcher, callback});
                return sticky;
            } catch (ReflectiveOperationException e) {
                throw new IllegalStateException("receiver registration failed", e);
            }
        }

        @Override public synchronized void close() {
            try {
                for (BroadcastReceiver receiver : receivers.keySet().toArray(new BroadcastReceiver[0])) {
                    unregisterReceiver(receiver);
                }
            } finally {
                events.quitSafely();
            }
        }

        @Override public synchronized void unregisterReceiver(BroadcastReceiver receiver) {
            Object[] entry = receivers.remove(receiver);
            if (entry == null) return;
            try {
                unregister.invoke(activity, entry[1]);
            } catch (ReflectiveOperationException e) {
                throw new IllegalStateException("receiver cleanup failed", e);
            }
        }
    }

    private static void showError(String scope, IkeException error) {
        String extra = error instanceof IkeProtocolException ? " " + ((IkeProtocolException) error).getErrorType() : "";
        System.out.println(scope + "-error " + error.getClass().getSimpleName() + extra);
    }

    private static IkeIdentification identity(int kind, String value) {
        switch (kind) {
            case 2: return new IkeFqdnIdentification(value);
            case 3: return new IkeRfc822AddrIdentification(value);
            case 11: return new IkeKeyIdIdentification(value.getBytes(StandardCharsets.US_ASCII));
            default: throw new IllegalArgumentException();
        }
    }
}
