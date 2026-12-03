package dev.zte.u30air;

import android.content.Context;
import android.net.ConnectivityManager;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.telephony.CarrierConfigManager;
import android.telephony.SmsManager;
import android.telephony.SubscriptionManager;
import android.telephony.TelephonyManager;
import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.net.InetAddress;
import java.nio.charset.StandardCharsets;
import java.util.Arrays;
import java.util.Base64;
import java.util.Locale;

/** Private pipe bridge for the standalone IMS SMS service. */
public final class WfcSim {
    public static void main(String[] args) {
        try {
            if (args.length != 2) throw new IllegalArgumentException();
            run(Integer.parseInt(args[0]), Integer.parseInt(args[1]));
        } catch (Exception failure) {
            System.out.println("error");
            System.exit(1);
        }
        System.exit(0);
    }

    private static void run(int slot, int subscription) throws Exception {
        Context context = WfcTunnel.systemContext();
        SubscriptionManager subscriptions = context.getSystemService(SubscriptionManager.class);
        var sim = subscriptions.getActiveSubscriptionInfoForSimSlotIndex(slot);
        if (sim == null || sim.getSubscriptionId() != subscription) throw new IllegalStateException();
        int subId = sim.getSubscriptionId();
        TelephonyManager phone = context.getSystemService(TelephonyManager.class).createForSubscriptionId(subId);
        String imsi = phone.getSubscriberId();
        String plmn = phone.getSimOperator();
        if (imsi == null || !imsi.matches("[0-9]{5,15}") || plmn == null || !plmn.matches("[0-9]{5,6}"))
            throw new IllegalStateException();
        String realm = "mnc" + String.format(Locale.ROOT, "%03d", Integer.parseInt(plmn.substring(3))) +
            ".mcc" + plmn.substring(0, 3);
        var config = context.getSystemService(CarrierConfigManager.class).getConfigForSubId(subId);
        if (config == null) throw new IllegalStateException();
        String gateway = WfcTunnel.gateway(config, phone.isNetworkRoaming(), realm);
        WfcIms.Identity identity = WfcIms.getIdentity(phone, imsi, realm);
        String smsc = SmsManager.getDefault().createForSubscriptionId(subId).getSmscAddress();
        emit("sim", imsi, plmn, phone.getImei(slot), identity.privateId, identity.publicId, identity.domain,
            smsc == null ? "" : smsc, gateway, WfcIms.smsIdentity(phone));

        BufferedReader control = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.US_ASCII));
        for (String line; (line = control.readLine()) != null; ) {
            var current = subscriptions.getActiveSubscriptionInfoForSimSlotIndex(slot);
            if (current == null || current.getSubscriptionId() != subId) return;
            String[] items = line.split(" ", 2);
            if (items.length != 2 || line.length() > 340) return;
            switch (items[0]) {
                case "dns":
                    if (!gateway.equalsIgnoreCase(items[1])) throw new IllegalArgumentException();
                    Network network = wifi(context);
                    if (network == null) throw new IllegalStateException();
                    String[] addresses = Arrays.stream(network.getAllByName(gateway)).map(InetAddress::getHostAddress)
                        .toArray(String[]::new);
                    emit("dns", addresses);
                    break;
                case "aka":
                case "eap":
                    byte[] nonce = Base64.getDecoder().decode(items[1]);
                    if (nonce.length != 32) throw new IllegalArgumentException();
                    WfcIms.AkaKeys key = WfcIms.authenticate(phone, identity.isim && items[0].equals("aka"), nonce);
                    Arrays.fill(nonce, (byte) 0);
                    if (key == null) {
                        System.out.println("reject");
                        break;
                    }
                    try {
                        var enc = Base64.getEncoder();
                        System.out.println("aka " + enc.encodeToString(key.response) + " " + enc.encodeToString(key.cipher) +
                            " " + enc.encodeToString(key.integrity) + " " + enc.encodeToString(key.sync));
                    } finally {
                        key.clear();
                    }
                    break;
                default: throw new IllegalArgumentException();
            }
        }
    }

    private static void emit(String tag, String... values) {
        StringBuilder line = new StringBuilder(tag);
        for (String value : values) {
            line.append(' ').append(value == null || value.isEmpty() ? "-" :
                Base64.getEncoder().encodeToString(value.getBytes(StandardCharsets.UTF_8)));
        }
        System.out.println(line);
    }

    private static Network wifi(Context context) {
        ConnectivityManager connectivity = context.getSystemService(ConnectivityManager.class);
        for (Network network : connectivity.getAllNetworks()) {
            var capabilities = connectivity.getNetworkCapabilities(network);
            var link = connectivity.getLinkProperties(network);
            if (capabilities != null && capabilities.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) &&
                link != null && "wlan0".equals(link.getInterfaceName())) return network;
        }
        return null;
    }
}
