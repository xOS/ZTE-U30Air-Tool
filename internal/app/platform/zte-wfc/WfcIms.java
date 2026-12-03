package dev.zte.u30air;

import android.content.Context;
import android.net.IpSecAlgorithm;
import android.net.IpSecManager;
import android.net.IpSecTransform;
import android.telephony.IccOpenLogicalChannelResponse;
import android.telephony.TelephonyManager;
import java.io.BufferedInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.net.SocketTimeoutException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;

final class WfcIms {
    private static final int SIP_PORT = 5060;
    private static final int EXPIRES = 3600;
    private static final String ISIM = "A0000000871004";
    private static final String USIM = "A0000000871002";
    private static final char[] HEX = "0123456789abcdef".toCharArray();

    // One-shot verification used by the SIM Management probe button.
    static void verifyRegistration(Context context, TelephonyManager phone, String imsi,
                                   String realmPart, InetAddress local, InetAddress proxy) throws Exception {
        Identity id = getIdentity(phone, imsi, realmPart);
        IpSecManager ipsec = context.getSystemService(IpSecManager.class);
        try (DatagramSocket initial = new DatagramSocket(new InetSocketAddress(local, 0));
             DatagramSocket server = new DatagramSocket(new InetSocketAddress(local, 0));
             Socket client = new Socket();
             IpSecManager.SecurityParameterIndex inboundClient = ipsec.allocateSecurityParameterIndex(local);
             IpSecManager.SecurityParameterIndex inboundServer = ipsec.allocateSecurityParameterIndex(local)) {
            client.bind(new InetSocketAddress(local, 0));
            initial.connect(proxy, SIP_PORT);
            Registration reg = new Registration(id, local, server.getLocalPort(), client.getLocalPort(),
                inboundClient.getSpi(), inboundServer.getSpi());
            int sequence = 1;
            int expiration = EXPIRES;
            WfcSip.SipMessage prompt = initialRequest(initial, reg, sequence, expiration, "");
            if (prompt.code == 423) {
                expiration = minimumExpiration(prompt);
                if (expiration < EXPIRES) return;
                prompt = initialRequest(initial, reg, ++sequence, expiration, "");
            }
            System.out.println("ims-initial " + prompt.code);
            if (prompt.code != 401) return;
            AkaSetup setup = negotiateChallenge(phone, id, initial, reg, sequence, expiration, prompt);
            if (setup == null) return;
            sequence = setup.sequence;
            prompt = setup.prompt;
            SecurityOffer offer = setup.offer;
            AkaKeys aka = setup.aka;
            System.out.println("ims-aka");
            try {
                reg.setChallenge(prompt.first("www-authenticate"), aka.response);
                try (IpSecManager.SecurityParameterIndex outbound = ipsec.allocateSecurityParameterIndex(proxy, offer.serverSpi);
                     IpSecTransform in = offer.transform(context, proxy, inboundClient, aka);
                     IpSecTransform out = offer.transform(context, local, outbound, aka)) {
                    ipsec.applyTransportModeTransform(client, IpSecManager.DIRECTION_IN, in);
                    ipsec.applyTransportModeTransform(client, IpSecManager.DIRECTION_OUT, out);
                    client.connect(new InetSocketAddress(proxy, offer.serverPort), 4500);
                    client.setSoTimeout(5000);
                    System.out.println("ims-esp-tcp");
                    InputStream input = new BufferedInputStream(client.getInputStream());
                    String verify = String.join(", ", prompt.values("security-server"));
                    WfcSip.SipMessage registered = protectedRequest(client, input, reg, verify, ++sequence, 1, expiration);
                    System.out.println("ims-register " + registered.code);
                    if (registered.code == 200) {
                        System.out.println("ims-binding " + (registered.values("contact").stream()
                            .anyMatch(contact -> contact.contains(reg.contactUser)) ? 1 : 0));
                        WfcSip.SipMessage removed = protectedRequest(client, input, reg, verify, ++sequence, 2, 0);
                        System.out.println("ims-deregister " + removed.code);
                    }
                }
            } finally {
                aka.clear();
            }
        }
    }

    static final class WfcImsClient implements AutoCloseable {
        private final Context context;
        private final TelephonyManager phone;
        private final Identity identity;
        private final InetAddress localAddr;
        private final InetAddress proxyAddr;
        private final String audioSockPath;
        private final WfcMedia.CodecCapabilities codecCaps;
        private final IpSecManager ipsec;

        private final Object writeLock = new Object();
        private final Object callLock = new Object();
        private final Map<String, CompletableFuture<WfcSip.SipMessage>> pendingTx = new ConcurrentHashMap<>();
        private final ScheduledExecutorService scheduler = Executors.newSingleThreadScheduledExecutor();

        private volatile boolean closed = false;
        private volatile boolean registered = false;
        private volatile boolean reauthInProgress = false;

        private DatagramSocket serverUdp;
        private Socket clientTcp;
        private InputStream tcpInput;
        private IpSecManager.SecurityParameterIndex inboundClientSpi;
        private IpSecManager.SecurityParameterIndex inboundServerSpi;
        private IpSecManager.SecurityParameterIndex outboundClientSpi;
        private IpSecManager.SecurityParameterIndex outboundServerSpi;
        private IpSecTransform inClientTransform;
        private IpSecTransform outClientTransform;
        private IpSecTransform inServerTransform;
        private IpSecTransform outServerTransform;

        private Registration reg;
        private String verifyHeader = "";
        private int sequence = 1;
        private int nonceCount = 0;
        private int expiresSec = EXPIRES;
        private int serverPort = SIP_PORT;
        private String associatedUri;
        private List<String> serviceRoutes = List.of();
        private ScheduledFuture<?> refreshTask;
        private ScheduledFuture<?> keepaliveTask;
        private Thread tcpThread;
        private Thread udpThread;

        private CallDialog activeCall;

        WfcImsClient(Context context, TelephonyManager phone, String imsi, String realmPart,
                     InetAddress localAddr, InetAddress proxyAddr, String audioSockPath,
                     WfcMedia.CodecCapabilities codecCaps) {
            this.context = context;
            this.phone = phone;
            this.identity = getIdentity(phone, imsi, realmPart);
            this.associatedUri = identity.publicId;
            this.localAddr = localAddr;
            this.proxyAddr = proxyAddr;
            this.audioSockPath = audioSockPath == null ? "" : audioSockPath;
            this.codecCaps = codecCaps == null ? new WfcMedia.CodecCapabilities(false, false) : codecCaps;
            this.ipsec = context.getSystemService(IpSecManager.class);
        }

        void start() throws Exception {
            establishRegistration(true);
            keepaliveTask = scheduler.scheduleAtFixedRate(this::sendKeepalive, 25, 25, TimeUnit.SECONDS);
        }

        private void establishRegistration(boolean initialStartup) throws Exception {
            DatagramSocket initial = new DatagramSocket(new InetSocketAddress(localAddr, 0));
            DatagramSocket newServer = new DatagramSocket(new InetSocketAddress(localAddr, 0));
            Socket newClient = new Socket();
            IpSecManager.SecurityParameterIndex inCliSpi = ipsec.allocateSecurityParameterIndex(localAddr);
            IpSecManager.SecurityParameterIndex inSrvSpi = ipsec.allocateSecurityParameterIndex(localAddr);
            boolean transferred = false;
            try {
                newClient.bind(new InetSocketAddress(localAddr, 0));
                initial.connect(proxyAddr, SIP_PORT);
                Registration newReg = new Registration(identity, localAddr, newServer.getLocalPort(),
                    newClient.getLocalPort(), inCliSpi.getSpi(), inSrvSpi.getSpi());
                int seq = 1;
                int exp = EXPIRES;
                WfcSip.SipMessage prompt = initialRequest(initial, newReg, seq, exp, "");
                if (prompt.code == 423) {
                    exp = minimumExpiration(prompt);
                    if (exp < 60) throw new IOException("invalid min-expires");
                    prompt = initialRequest(initial, newReg, ++seq, exp, "");
                }
                if (initialStartup) System.out.println("ims-initial " + prompt.code);
                if (prompt.code != 401) {
                    if (prompt.code == 200) {
                        throw new IOException("carrier returned 200 without sec-agree");
                    }
                    throw new IOException("initial REGISTER failed: " + prompt.code);
                }
                AkaSetup setup = negotiateChallenge(phone, identity, initial, newReg, seq, exp, prompt);
                if (setup == null) throw new IOException("SIM AKA authentication failed");
                seq = setup.sequence;
                prompt = setup.prompt;
                SecurityOffer offer = setup.offer;
                AkaKeys aka = setup.aka;
                if (initialStartup) System.out.println("ims-aka");

                IpSecManager.SecurityParameterIndex outCliSpi = null;
                IpSecManager.SecurityParameterIndex outSrvSpi = null;
                IpSecTransform inCliTr = null;
                IpSecTransform outCliTr = null;
                IpSecTransform inSrvTr = null;
                IpSecTransform outSrvTr = null;
                try {
                    newReg.setChallenge(prompt.first("www-authenticate"), aka.response);
                    outCliSpi = ipsec.allocateSecurityParameterIndex(proxyAddr, offer.serverSpi);
                    inCliTr = offer.transform(context, proxyAddr, inCliSpi, aka);
                    outCliTr = offer.transform(context, localAddr, outCliSpi, aka);
                    ipsec.applyTransportModeTransform(newClient, IpSecManager.DIRECTION_IN, inCliTr);
                    ipsec.applyTransportModeTransform(newClient, IpSecManager.DIRECTION_OUT, outCliTr);

                    if (offer.serverClientSpi != 0) {
                        try {
                            outSrvSpi = ipsec.allocateSecurityParameterIndex(proxyAddr, offer.serverClientSpi);
                            inSrvTr = offer.transform(context, proxyAddr, inSrvSpi, aka);
                            outSrvTr = offer.transform(context, localAddr, outSrvSpi, aka);
                            ipsec.applyTransportModeTransform(newServer, IpSecManager.DIRECTION_IN, inSrvTr);
                            ipsec.applyTransportModeTransform(newServer, IpSecManager.DIRECTION_OUT, outSrvTr);
                        } catch (Throwable ignored) {
                            closeTransform(outSrvTr); outSrvTr = null;
                            closeTransform(inSrvTr); inSrvTr = null;
                            closeSpi(outSrvSpi); outSrvSpi = null;
                        }
                    }
                } finally {
                    aka.clear();
                }

                newClient.connect(new InetSocketAddress(proxyAddr, offer.serverPort), 5000);
                newClient.setSoTimeout(5000);
                if (initialStartup) System.out.println("ims-esp-tcp");

                InputStream input = new BufferedInputStream(newClient.getInputStream());
                String verify = String.join(", ", prompt.values("security-server"));
                int nc = 1;
                WfcSip.SipMessage reply = protectedRequest(newClient, input, newReg, verify, ++seq, nc, exp);
                if (initialStartup) System.out.println("ims-register " + reply.code);
                if (reply.code != 200) {
                    System.out.println("ims-reg-failed " + reply.code);
                    throw new IOException("protected REGISTER failed: " + reply.code);
                }

                newClient.setSoTimeout(0);
                closeSecurityResources();

                this.serverUdp = newServer;
                this.clientTcp = newClient;
                this.tcpInput = input;
                this.inboundClientSpi = inCliSpi;
                this.inboundServerSpi = inSrvSpi;
                this.outboundClientSpi = outCliSpi;
                this.outboundServerSpi = outSrvSpi;
                this.inClientTransform = inCliTr;
                this.outClientTransform = outCliTr;
                this.inServerTransform = inSrvTr;
                this.outServerTransform = outSrvTr;
                this.reg = newReg;
                this.verifyHeader = verify;
                this.sequence = seq;
                this.nonceCount = nc;
                this.serverPort = offer.serverPort;
                transferred = true;

                parseRegisterOk(reply, exp);
                registered = true;
                System.out.println("ims-registered " + expiresSec);
                startReaderLoops();
                scheduleRefresh();
            } finally {
                try { initial.close(); } catch (Exception ignored) { }
                if (!transferred) {
                    try { newClient.close(); } catch (Exception ignored) { }
                    try { newServer.close(); } catch (Exception ignored) { }
                    closeSpi(inCliSpi);
                    closeSpi(inSrvSpi);
                }
            }
        }

        private void parseRegisterOk(WfcSip.SipMessage reply, int defaultExpires) {
            List<String> associated = WfcSip.splitAllHeaders(reply.values("p-associated-uri"));
            String preferred = "";
            for (String entry : associated) {
                String uri = WfcSip.extractUri(entry);
                if (uri.startsWith("sip:+") || uri.startsWith("tel:+")) {
                    preferred = uri;
                    break;
                }
                if (preferred.isEmpty() && !uri.isEmpty()) preferred = uri;
            }
            if (!preferred.isEmpty()) associatedUri = preferred;

            List<String> routes = new ArrayList<>();
            for (String r : WfcSip.splitAllHeaders(reply.values("service-route"))) {
                String uri = WfcSip.extractUri(r);
                if (!uri.isEmpty()) routes.add(uri);
            }
            serviceRoutes = routes;

            int exp = defaultExpires;
            for (String contact : WfcSip.splitAllHeaders(reply.values("contact"))) {
                String val = WfcSip.param(contact, "expires");
                if (val.matches("[0-9]{1,6}")) {
                    exp = Integer.parseInt(val);
                    break;
                }
            }
            if (exp == defaultExpires) {
                String expHeader = reply.first("expires").trim();
                if (expHeader.matches("[0-9]{1,6}")) exp = Integer.parseInt(expHeader);
            }
            expiresSec = Math.max(120, Math.min(7200, exp));
        }

        private void startReaderLoops() {
            final Socket sock = this.clientTcp;
            final InputStream in = this.tcpInput;
            tcpThread = new Thread(() -> {
                try {
                    while (!closed && clientTcp == sock) {
                        WfcSip.SipMessage msg = WfcSip.SipMessage.read(in);
                        dispatchIncoming(msg);
                    }
                } catch (Throwable err) {
                    if (!closed && !reauthInProgress && clientTcp == sock) {
                        registered = false;
                        System.out.println("ims-reg-failed 0");
                        scheduler.execute(this::reconnectIfAlive);
                    }
                }
            }, "zte-wfc-sip-tcp");
            tcpThread.setDaemon(true);
            tcpThread.start();

            final DatagramSocket udp = this.serverUdp;
            if (udp != null && inServerTransform != null) {
                udpThread = new Thread(() -> {
                    byte[] buf = new byte[WfcSip.MAX_SIP];
                    while (!closed && serverUdp == udp) {
                        try {
                            DatagramPacket pkt = new DatagramPacket(buf, buf.length);
                            udp.receive(pkt);
                            if (pkt.getLength() > 16) {
                                WfcSip.SipMessage msg = WfcSip.SipMessage.parseDatagram(buf, pkt.getLength());
                                dispatchIncoming(msg);
                            }
                        } catch (IOException ignored) {
                            if (closed || serverUdp != udp) break;
                        }
                    }
                }, "zte-wfc-sip-udp");
                udpThread.setDaemon(true);
                udpThread.start();
            }
        }

        private void scheduleRefresh() {
            if (refreshTask != null) refreshTask.cancel(false);
            long delay = Math.max(60L, (long) expiresSec * 3L / 4L);
            refreshTask = scheduler.schedule(this::refreshRegistration, delay, TimeUnit.SECONDS);
        }

        void refreshRegistration() {
            if (closed || reauthInProgress) return;
            try {
                int seq = nextSequence();
                int nc = nextNonceCount();
                String branch = token();
                byte[] pkt = reg.packet("TCP", clientTcp.getLocalPort(), branch, seq, EXPIRES,
                    verifyHeader, reg.authorization(true, nc, ""));
                WfcSip.SipMessage reply = sendRequestAndWait(pkt, reg.callId, seq, "REGISTER", branch, 8000);
                if (reply.code == 200) {
                    parseRegisterOk(reply, EXPIRES);
                    registered = true;
                    System.out.println("ims-registered " + expiresSec);
                    scheduleRefresh();
                    return;
                }
                if (reply.code == 401) {
                    reconnectIfAlive();
                    return;
                }
                registered = false;
                System.out.println("ims-reg-failed " + reply.code);
            } catch (Exception err) {
                if (!closed) reconnectIfAlive();
            }
        }

        private synchronized void reconnectIfAlive() {
            if (closed || reauthInProgress) return;
            synchronized (callLock) {
                if (activeCall != null) {
                    refreshTask = scheduler.schedule(this::reconnectIfAlive, 15, TimeUnit.SECONDS);
                    return;
                }
            }
            reauthInProgress = true;
            try {
                establishRegistration(false);
            } catch (Exception err) {
                registered = false;
                if (!closed) {
                    refreshTask = scheduler.schedule(this::reconnectIfAlive, 10, TimeUnit.SECONDS);
                }
            } finally {
                reauthInProgress = false;
            }
        }

        private void sendKeepalive() {
            if (closed || !registered) return;
            Socket sock = clientTcp;
            if (sock == null || sock.isClosed()) return;
            try {
                sendRaw("\r\n\r\n".getBytes(StandardCharsets.US_ASCII));
            } catch (IOException ignored) { }
        }

        private void sendRaw(byte[] data) throws IOException {
            synchronized (writeLock) {
                if (clientTcp == null || clientTcp.isClosed()) throw new IOException("SIP TCP closed");
                OutputStream out = clientTcp.getOutputStream();
                out.write(data);
                out.flush();
            }
        }

        private WfcSip.SipMessage sendRequestAndWait(byte[] data, String callId, int seq, String method,
                                                     String branch, long timeoutMs) throws Exception {
            CompletableFuture<WfcSip.SipMessage> future = new CompletableFuture<>();
            pendingTx.put(branch, future);
            try {
                sendRaw(data);
                return future.get(timeoutMs, TimeUnit.MILLISECONDS);
            } finally {
                pendingTx.remove(branch);
            }
        }

        private void dispatchIncoming(WfcSip.SipMessage msg) {
            if (msg == null) return;
            if (!msg.isRequest) {
                String branch = WfcSip.param(msg.first("via"), "branch");
                String rawBranch = branch.startsWith("z9hG4bK") ? branch.substring(7) : branch;
                CompletableFuture<WfcSip.SipMessage> waiter = pendingTx.get(rawBranch);
                if (waiter != null && msg.code >= 200 &&
                        msg.first("call-id").equals(reg != null ? reg.callId : msg.first("call-id"))) {
                    if (!"INVITE".equalsIgnoreCase(msg.cseqMethod())) {
                        waiter.complete(msg);
                        return;
                    }
                }
                CallDialog call;
                synchronized (callLock) {
                    call = activeCall;
                }
                if (call != null && call.callId.equals(msg.first("call-id"))) {
                    call.onResponse(msg);
                }
                return;
            }

            switch (msg.method) {
                case "OPTIONS":
                    replySimple(msg, 200, "OK", null);
                    break;
                case "NOTIFY":
                    replySimple(msg, 200, "OK", null);
                    String body = msg.bodyText().toLowerCase(Locale.ROOT);
                    if (msg.first("event").toLowerCase(Locale.ROOT).startsWith("reg") &&
                            (body.contains("terminated") || body.contains("rejected") || body.contains("deactivated"))) {
                        registered = false;
                        scheduler.execute(this::reconnectIfAlive);
                    }
                    break;
                case "INVITE":
                    handleIncomingInvite(msg);
                    break;
                case "ACK":
                case "CANCEL":
                case "BYE":
                case "PRACK":
                case "UPDATE":
                case "INFO":
                    CallDialog call;
                    synchronized (callLock) {
                        call = activeCall;
                    }
                    if (call != null && call.callId.equals(msg.first("call-id"))) {
                        call.onRequest(msg);
                    } else {
                        replySimple(msg, "CANCEL".equals(msg.method) ? 481 : 481, "Call/Transaction Does Not Exist", null);
                    }
                    break;
                default:
                    replySimple(msg, 405, "Method Not Allowed", null);
                    break;
            }
        }

        private void replySimple(WfcSip.SipMessage req, int code, String reason, String toTag) {
            try {
                String contact = (code >= 200 && code < 300 && reg != null) ? reg.tcpContact : null;
                String resp = WfcSip.buildResponse(req, code, reason, toTag, contact, null, null);
                sendRaw(resp.getBytes(StandardCharsets.US_ASCII));
            } catch (IOException ignored) { }
        }

        void dial(String callId, String number) {
            if (!registered || reg == null) {
                System.out.println("call-state " + callId + " ended not-registered");
                return;
            }
            CallDialog dialog;
            synchronized (callLock) {
                if (activeCall != null) {
                    System.out.println("call-state " + callId + " ended busy");
                    return;
                }
                try {
                    dialog = new CallDialog(callId, false, number);
                    activeCall = dialog;
                } catch (Exception err) {
                    System.out.println("call-state " + callId + " ended media-error");
                    return;
                }
            }
            dialog.startOutgoing();
        }

        void answer(String callId) {
            CallDialog call;
            synchronized (callLock) {
                call = activeCall;
            }
            if (call != null && call.callId.equals(callId)) {
                call.answer();
            }
        }

        void hangup(String callId) {
            CallDialog call;
            synchronized (callLock) {
                call = activeCall;
            }
            if (call != null && (callId.isEmpty() || call.callId.equals(callId))) {
                call.hangup("local");
            }
        }

        void dtmf(String callId, char digit) {
            CallDialog call;
            synchronized (callLock) {
                call = activeCall;
            }
            if (call != null && (callId.isEmpty() || call.callId.equals(callId))) {
                call.sendDtmf(digit);
            }
        }

        private void handleIncomingInvite(WfcSip.SipMessage req) {
            replySimple(req, 100, "Trying", null);
            CallDialog existing;
            synchronized (callLock) {
                existing = activeCall;
            }
            if (existing != null) {
                if (existing.callId.equals(req.first("call-id"))) {
                    existing.onReInvite(req);
                    return;
                }
                replySimple(req, 486, "Busy Here", token().substring(0, 12));
                return;
            }
            String number = WfcSip.extractNumber(req.first("p-asserted-identity"));
            if (number.isEmpty()) number = WfcSip.extractNumber(req.first("from"));
            String callId = "wfc-" + token().substring(0, 12);
            CallDialog dialog;
            synchronized (callLock) {
                if (activeCall != null) {
                    replySimple(req, 486, "Busy Here", token().substring(0, 12));
                    return;
                }
                try {
                    dialog = new CallDialog(callId, true, number);
                    activeCall = dialog;
                } catch (Exception err) {
                    replySimple(req, 500, "Media Initialization Failed", token().substring(0, 12));
                    return;
                }
            }
            dialog.startIncoming(req);
        }

        private synchronized int nextSequence() { return ++sequence; }
        private synchronized int nextNonceCount() { return ++nonceCount; }

        private final class CallDialog {
            final String callId;
            final boolean incoming;
            final String number;
            final WfcMedia media;
            final String localTag = token().substring(0, 16);

            String sipCallId;
            String localUri;
            String remoteUri;
            String remoteTag = "";
            String remoteTarget = "";
            List<String> routeSet = List.of();
            int localCseq = 1;
            int rseq = 1;

            WfcSip.SipMessage inviteReq;
            WfcSip.SdpSession.NegotiatedMedia negotiated;
            String inviteBranch;
            int inviteCseq;
            String state = "init";
            boolean ackReceived = false;
            boolean ended = false;
            ScheduledFuture<?> okRetransmit;

            CallDialog(String callId, boolean incoming, String number) throws IOException {
                this.callId = callId;
                this.incoming = incoming;
                this.number = number == null ? "" : number;
                this.media = new WfcMedia(localAddr, audioSockPath, codecCaps);
            }

            void startOutgoing() {
                sipCallId = token() + "@zte-u30air";
                localUri = associatedUri;
                String cleanNum = number;
                remoteUri = "sip:" + cleanNum + "@" + identity.domain + ";user=phone";
                remoteTarget = remoteUri;
                routeSet = buildInitialRoutes();
                inviteBranch = token();
                inviteCseq = 1;
                localCseq = 1;
                state = "dialing";

                byte[] offer = WfcSip.SdpSession.buildOffer(localAddr.getHostAddress(),
                    media.rtpPort, media.rtcpPort, codecCaps.amrWb, codecCaps.amrNb);
                String msg = buildRequest("INVITE", remoteUri, routeSet, inviteBranch, inviteCseq,
                    List.of(
                        "P-Preferred-Identity: <" + localUri + ">",
                        "Allow: INVITE, ACK, CANCEL, BYE, UPDATE, PRACK, INFO, OPTIONS, NOTIFY, REFER",
                        "Supported: 100rel, timer, replaces",
                        "Session-Expires: 1800",
                        "Min-SE: 90",
                        "P-Access-Network-Info: IEEE-802.11"
                    ), offer);
                try {
                    sendRaw(msg.getBytes(StandardCharsets.US_ASCII));
                    System.out.println("call-state " + callId + " dialing " + number);
                } catch (IOException err) {
                    finish("send-failed");
                }
            }

            void startIncoming(WfcSip.SipMessage req) {
                inviteReq = req;
                sipCallId = req.first("call-id");
                remoteUri = req.first("from");
                localUri = req.first("to");
                remoteTag = WfcSip.param(remoteUri, "tag");
                remoteTarget = WfcSip.extractUri(req.first("contact"));
                if (remoteTarget.isEmpty()) remoteTarget = WfcSip.extractUri(remoteUri);

                List<String> rr = WfcSip.splitAllHeaders(req.values("record-route"));
                routeSet = new ArrayList<>(rr);

                WfcSip.SdpSession remoteSdp = WfcSip.SdpSession.parse(req.bodyText());
                negotiated = WfcSip.SdpSession.negotiate(remoteSdp, localAddr.getHostAddress(),
                    media.rtpPort, media.rtcpPort, codecCaps.amrWb, codecCaps.amrNb, true);
                if (negotiated == null) {
                    replySimple(req, 488, "Not Acceptable Here", localTag);
                    finish("codec-mismatch");
                    return;
                }
                state = "incoming";
                List<String> extra = new ArrayList<>();
                extra.add("Allow: INVITE, ACK, CANCEL, BYE, UPDATE, PRACK, INFO, OPTIONS, NOTIFY, REFER");
                if (WfcSip.hasToken(req.values("supported"), "100rel") || WfcSip.hasToken(req.values("require"), "100rel")) {
                    extra.add("Require: 100rel");
                    extra.add("RSeq: " + rseq);
                }
                try {
                    String ringing = WfcSip.buildResponse(req, 180, "Ringing", localTag, reg.tcpContact, extra, null);
                    sendRaw(ringing.getBytes(StandardCharsets.US_ASCII));
                    System.out.println("call-state " + callId + " incoming " + number);
                } catch (IOException err) {
                    finish("send-failed");
                }
            }

            synchronized void answer() {
                if (ended || !incoming || !"incoming".equals(state) || inviteReq == null || negotiated == null) return;
                state = "active";
                media.configure(negotiated);
                System.out.println("call-media " + callId + " " + negotiated.codec.name + " " +
                    negotiated.codec.clockRate + " " + negotiated.codec.octetAligned);
                send200OkWithRetransmit();
                System.out.println("call-state " + callId + " active");
            }

            private void send200OkWithRetransmit() {
                final String resp = WfcSip.buildResponse(inviteReq, 200, "OK", localTag, reg.tcpContact,
                    List.of(
                        "Allow: INVITE, ACK, CANCEL, BYE, UPDATE, PRACK, INFO, OPTIONS, NOTIFY, REFER",
                        "Supported: 100rel, timer, replaces"
                    ), negotiated.answerSdp);
                try {
                    sendRaw(resp.getBytes(StandardCharsets.US_ASCII));
                } catch (IOException err) {
                    finish("send-failed");
                    return;
                }
                okRetransmit = scheduler.scheduleAtFixedRate(() -> {
                    synchronized (CallDialog.this) {
                        if (ended || ackReceived) {
                            if (okRetransmit != null) okRetransmit.cancel(false);
                            return;
                        }
                        try {
                            sendRaw(resp.getBytes(StandardCharsets.US_ASCII));
                        } catch (IOException ignored) { }
                    }
                }, 600, 1200, TimeUnit.MILLISECONDS);
            }

            synchronized void onReInvite(WfcSip.SipMessage req) {
                if (ended) return;
                WfcSip.SdpSession remoteSdp = WfcSip.SdpSession.parse(req.bodyText());
                if (remoteSdp.audioPort > 0) {
                    WfcSip.SdpSession.NegotiatedMedia next = WfcSip.SdpSession.negotiate(remoteSdp,
                        localAddr.getHostAddress(), media.rtpPort, media.rtcpPort,
                        codecCaps.amrWb, codecCaps.amrNb, true);
                    if (next == null) {
                        replySimple(req, 488, "Not Acceptable Here", localTag);
                        return;
                    }
                    negotiated = next;
                    media.configure(next);
                }
                byte[] body = negotiated != null ? negotiated.answerSdp : new byte[0];
                try {
                    String ok = WfcSip.buildResponse(req, 200, "OK", localTag, reg.tcpContact,
                        List.of("Allow: INVITE, ACK, CANCEL, BYE, UPDATE, PRACK, INFO, OPTIONS, NOTIFY, REFER"), body);
                    sendRaw(ok.getBytes(StandardCharsets.US_ASCII));
                } catch (IOException ignored) { }
            }

            synchronized void onRequest(WfcSip.SipMessage req) {
                if (ended) return;
                switch (req.method) {
                    case "ACK":
                        ackReceived = true;
                        if (okRetransmit != null) okRetransmit.cancel(false);
                        break;
                    case "PRACK":
                        try {
                            sendRaw(WfcSip.buildResponse(req, 200, "OK", localTag, reg.tcpContact, null, null)
                                .getBytes(StandardCharsets.US_ASCII));
                        } catch (IOException ignored) { }
                        break;
                    case "UPDATE":
                        onReInvite(req);
                        break;
                    case "INFO":
                        replySimple(req, 200, "OK", localTag);
                        break;
                    case "CANCEL":
                        replySimple(req, 200, "OK", null);
                        if (incoming && !"active".equals(state) && inviteReq != null) {
                            replySimple(inviteReq, 487, "Request Terminated", localTag);
                            finish("cancelled");
                        }
                        break;
                    case "BYE":
                        replySimple(req, 200, "OK", localTag);
                        finish("remote");
                        break;
                    default:
                        replySimple(req, 200, "OK", localTag);
                        break;
                }
            }

            synchronized void onResponse(WfcSip.SipMessage resp) {
                if (ended) return;
                String method = resp.cseqMethod();
                if (!"INVITE".equals(method)) return;

                if (!resp.first("to").isEmpty()) {
                    String tag = WfcSip.param(resp.first("to"), "tag");
                    if (!tag.isEmpty()) remoteTag = tag;
                }
                String contact = WfcSip.extractUri(resp.first("contact"));
                if (!contact.isEmpty()) remoteTarget = contact;

                List<String> rr = WfcSip.splitAllHeaders(resp.values("record-route"));
                if (!rr.isEmpty()) {
                    List<String> reversed = new ArrayList<>(rr);
                    Collections.reverse(reversed);
                    routeSet = reversed;
                }

                if (resp.code >= 100 && resp.code < 200) {
                    if (resp.code > 100 && WfcSip.hasToken(resp.values("require"), "100rel")) {
                        sendPrack(resp);
                    }
                    if (resp.body.length > 0) {
                        WfcSip.SdpSession sdp = WfcSip.SdpSession.parse(resp.bodyText());
                        WfcSip.SdpSession.NegotiatedMedia med = WfcSip.SdpSession.negotiate(sdp,
                            localAddr.getHostAddress(), media.rtpPort, media.rtcpPort,
                            codecCaps.amrWb, codecCaps.amrNb, true);
                        if (med != null) {
                            negotiated = med;
                            media.configure(med);
                            if (sdp.hasPrecondition) {
                                sendUpdate(med.answerSdp);
                            }
                        }
                    }
                    if (resp.code == 180 && !"alerting".equals(state) && !"active".equals(state)) {
                        state = "alerting";
                        System.out.println("call-state " + callId + " alerting");
                    }
                    return;
                }

                if (resp.code >= 200 && resp.code < 300) {
                    if (resp.body.length > 0) {
                        WfcSip.SdpSession sdp = WfcSip.SdpSession.parse(resp.bodyText());
                        WfcSip.SdpSession.NegotiatedMedia med = WfcSip.SdpSession.negotiate(sdp,
                            localAddr.getHostAddress(), media.rtpPort, media.rtcpPort,
                            codecCaps.amrWb, codecCaps.amrNb, true);
                        if (med != null) {
                            negotiated = med;
                            media.configure(med);
                        }
                    }
                    sendAck(resp.code == 200);
                    if (!"active".equals(state)) {
                        state = "active";
                        if (negotiated != null) {
                            System.out.println("call-media " + callId + " " + negotiated.codec.name + " " +
                                negotiated.codec.clockRate + " " + negotiated.codec.octetAligned);
                        }
                        System.out.println("call-state " + callId + " active");
                    }
                    return;
                }

                sendAck(false);
                finish("fail-" + resp.code);
            }

            synchronized void hangup(String reason) {
                if (ended) return;
                if (incoming && !"active".equals(state) && inviteReq != null) {
                    replySimple(inviteReq, 486, "Busy Here", localTag);
                    finish("rejected");
                    return;
                }
                if (!incoming && !"active".equals(state)) {
                    String cancel = buildCancel();
                    try {
                        sendRaw(cancel.getBytes(StandardCharsets.US_ASCII));
                    } catch (IOException ignored) { }
                    finish(reason);
                    return;
                }
                int seq = ++localCseq;
                String bye = buildRequest("BYE", remoteTarget, routeSet, token(), seq, null, null);
                try {
                    sendRaw(bye.getBytes(StandardCharsets.US_ASCII));
                } catch (IOException ignored) { }
                finish(reason);
            }

            void sendDtmf(char digit) {
                WfcSip.SdpSession.NegotiatedMedia med = negotiated;
                if (med != null && med.dtmf != null) {
                    media.sendDtmf(digit);
                    return;
                }
                synchronized (this) {
                    if (ended) return;
                    byte[] body = ("Signal=" + digit + "\r\nDuration=160\r\n").getBytes(StandardCharsets.US_ASCII);
                    String info = buildRequest("INFO", remoteTarget, routeSet, token(), ++localCseq,
                        List.of("Content-Type: application/dtmf-relay"), body);
                    try {
                        sendRaw(info.getBytes(StandardCharsets.US_ASCII));
                    } catch (IOException ignored) { }
                }
            }

            private void sendPrack(WfcSip.SipMessage resp1xx) {
                String rseqVal = resp1xx.first("rseq").trim();
                if (rseqVal.isEmpty()) return;
                String prack = buildRequest("PRACK", remoteTarget, routeSet, token(), ++localCseq,
                    List.of("RAck: " + rseqVal + " " + resp1xx.first("cseq").trim()), null);
                try {
                    sendRaw(prack.getBytes(StandardCharsets.US_ASCII));
                } catch (IOException ignored) { }
            }

            private void sendUpdate(byte[] sdp) {
                String update = buildRequest("UPDATE", remoteTarget, routeSet, token(), ++localCseq, null, sdp);
                try {
                    sendRaw(update.getBytes(StandardCharsets.US_ASCII));
                } catch (IOException ignored) { }
            }

            private void sendAck(boolean is2xx) {
                String ack = buildRequest("ACK", remoteTarget, is2xx ? routeSet : buildInitialRoutes(),
                    is2xx ? token() : inviteBranch, inviteCseq, null, null);
                try {
                    sendRaw(ack.getBytes(StandardCharsets.US_ASCII));
                } catch (IOException ignored) { }
            }

            private List<String> buildInitialRoutes() {
                List<String> routes = new ArrayList<>();
                routes.add("<sip:" + WfcSip.formatHost(proxyAddr.getHostAddress()) + ":" + serverPort + ";transport=tcp;lr>");
                for (String sr : serviceRoutes) {
                    routes.add("<" + sr + ">");
                }
                return routes;
            }

            private String buildCancel() {
                StringBuilder sb = new StringBuilder();
                sb.append("CANCEL ").append(remoteUri).append(" SIP/2.0\r\n");
                sb.append("Via: SIP/2.0/TCP ").append(WfcSip.formatHost(localAddr.getHostAddress())).append(':')
                    .append(clientTcp.getLocalPort()).append(";branch=z9hG4bK").append(inviteBranch).append(";rport\r\n");
                for (String r : buildInitialRoutes()) {
                    sb.append("Route: ").append(r).append("\r\n");
                }
                sb.append("Max-Forwards: 70\r\n");
                sb.append("From: <").append(localUri).append(">;tag=").append(localTag).append("\r\n");
                sb.append("To: <").append(remoteUri).append(">\r\n");
                sb.append("Call-ID: ").append(sipCallId).append("\r\n");
                sb.append("CSeq: ").append(inviteCseq).append(" CANCEL\r\n");
                sb.append("User-Agent: ZTE-U30Air-WFC/1.0\r\nContent-Length: 0\r\n\r\n");
                return sb.toString();
            }

            private String buildRequest(String method, String targetUri, List<String> routes, String branch,
                                        int cseq, List<String> extraHeaders, byte[] body) {
                StringBuilder sb = new StringBuilder();
                sb.append(method).append(' ').append(targetUri).append(" SIP/2.0\r\n");
                sb.append("Via: SIP/2.0/TCP ").append(WfcSip.formatHost(localAddr.getHostAddress())).append(':')
                    .append(clientTcp.getLocalPort()).append(";branch=z9hG4bK").append(branch).append(";rport\r\n");
                if (routes != null) {
                    for (String r : routes) {
                        String wrapped = r.startsWith("<") ? r : "<" + r + ">";
                        sb.append("Route: ").append(wrapped).append("\r\n");
                    }
                }
                sb.append("Max-Forwards: 70\r\n");
                if (incoming) {
                    sb.append("From: ").append(WfcSip.withToTag(localUri, localTag)).append("\r\n");
                    sb.append("To: ").append(remoteUri).append("\r\n");
                } else {
                    sb.append("From: <").append(localUri).append(">;tag=").append(localTag).append("\r\n");
                    sb.append("To: <").append(remoteUri).append('>');
                    if (!remoteTag.isEmpty()) sb.append(";tag=").append(remoteTag);
                    sb.append("\r\n");
                }
                sb.append("Call-ID: ").append(sipCallId).append("\r\n");
                sb.append("CSeq: ").append(cseq).append(' ').append(method).append("\r\n");
                if (reg != null) {
                    sb.append("Contact: <").append(reg.tcpContact).append(">\r\n");
                }
                sb.append("User-Agent: ZTE-U30Air-WFC/1.0\r\n");
                boolean hasContentType = false;
                if (extraHeaders != null) {
                    for (String h : extraHeaders) {
                        if (h.toLowerCase(Locale.ROOT).startsWith("content-type:")) hasContentType = true;
                        sb.append(h).append("\r\n");
                    }
                }
                if (body != null && body.length > 0) {
                    if (!hasContentType) sb.append("Content-Type: application/sdp\r\n");
                    sb.append("Content-Length: ").append(body.length).append("\r\n\r\n");
                    sb.append(new String(body, StandardCharsets.US_ASCII));
                } else {
                    sb.append("Content-Length: 0\r\n\r\n");
                }
                return sb.toString();
            }

            synchronized void finish(String reason) {
                if (ended) return;
                ended = true;
                state = "ended";
                if (okRetransmit != null) okRetransmit.cancel(false);
                media.close();
                synchronized (callLock) {
                    if (activeCall == this) activeCall = null;
                }
                System.out.println("call-state " + callId + " ended " + reason);
            }
        }

        private void closeSecurityResources() {
            closeTransform(inClientTransform); inClientTransform = null;
            closeTransform(outClientTransform); outClientTransform = null;
            closeTransform(inServerTransform); inServerTransform = null;
            closeTransform(outServerTransform); outServerTransform = null;
            closeSpi(inboundClientSpi); inboundClientSpi = null;
            closeSpi(inboundServerSpi); inboundServerSpi = null;
            closeSpi(outboundClientSpi); outboundClientSpi = null;
            closeSpi(outboundServerSpi); outboundServerSpi = null;
            if (clientTcp != null) {
                try { clientTcp.close(); } catch (Exception ignored) { }
                clientTcp = null;
            }
            if (serverUdp != null) {
                try { serverUdp.close(); } catch (Exception ignored) { }
                serverUdp = null;
            }
        }

        @Override
        public void close() {
            if (closed) return;
            closed = true;
            if (refreshTask != null) refreshTask.cancel(false);
            if (keepaliveTask != null) keepaliveTask.cancel(false);
            CallDialog call;
            synchronized (callLock) {
                call = activeCall;
            }
            if (call != null) {
                call.hangup("shutdown");
            }
            if (registered && reg != null && clientTcp != null && !clientTcp.isClosed()) {
                try {
                    int seq = nextSequence();
                    int nc = nextNonceCount();
                    String branch = token();
                    byte[] dereg = reg.packet("TCP", clientTcp.getLocalPort(), branch, seq, 0,
                        verifyHeader, reg.authorization(true, nc, ""));
                    WfcSip.SipMessage reply = sendRequestAndWait(dereg, reg.callId, seq, "REGISTER", branch, 2000);
                    System.out.println("ims-deregister " + reply.code);
                } catch (Exception ignored) { }
            }
            registered = false;
            for (CompletableFuture<WfcSip.SipMessage> f : pendingTx.values()) {
                f.cancel(true);
            }
            pendingTx.clear();
            closeSecurityResources();
            scheduler.shutdownNow();
            System.out.println("ims-deregistered");
        }

        private static void closeTransform(IpSecTransform tr) {
            if (tr != null) try { tr.close(); } catch (Exception ignored) { }
        }

        private static void closeSpi(IpSecManager.SecurityParameterIndex spi) {
            if (spi != null) try { spi.close(); } catch (Exception ignored) { }
        }
    }

    private static final class AkaSetup {
        final int sequence;
        final WfcSip.SipMessage prompt;
        final SecurityOffer offer;
        final AkaKeys aka;

        AkaSetup(int sequence, WfcSip.SipMessage prompt, SecurityOffer offer, AkaKeys aka) {
            this.sequence = sequence;
            this.prompt = prompt;
            this.offer = offer;
            this.aka = aka;
        }
    }

    private static AkaSetup negotiateChallenge(TelephonyManager phone, Identity id, DatagramSocket initial,
                                               Registration reg, int sequence, int expiration,
                                               WfcSip.SipMessage prompt) throws Exception {
        String authenticate = prompt.first("www-authenticate");
        String algorithm = WfcSip.param(authenticate, "algorithm");
        String nonce = WfcSip.param(authenticate, "nonce");
        if (!algorithm.equalsIgnoreCase("AKAv1-MD5") || nonce.isEmpty()) return null;
        SecurityOffer offer = SecurityOffer.choose(prompt.values("security-server"));
        if (offer == null) return null;

        byte[] challenge = Base64.getDecoder().decode(nonce);
        if (challenge.length < 32 || challenge.length > 768) return null;
        AkaKeys aka = authenticate(phone, id.isim, challenge);
        if (aka == null) return null;
        if (aka.sync.length > 0) {
            System.out.println("ims-aka-sync");
            String previous = nonce;
            String resync;
            try {
                reg.setChallenge(authenticate, aka.response);
                resync = reg.authorization(false, 1, Base64.getEncoder().encodeToString(aka.sync));
            } finally {
                aka.clear();
            }
            prompt = initialRequest(initial, reg, ++sequence, expiration, resync);
            if (prompt.code != 401) return null;
            authenticate = prompt.first("www-authenticate");
            nonce = WfcSip.param(authenticate, "nonce");
            if (!WfcSip.param(authenticate, "algorithm").equalsIgnoreCase("AKAv1-MD5") || nonce.equals(previous)) return null;
            challenge = Base64.getDecoder().decode(nonce);
            if (challenge.length < 32 || challenge.length > 768) return null;
            offer = SecurityOffer.choose(prompt.values("security-server"));
            if (offer == null) return null;
            aka = authenticate(phone, id.isim, challenge);
            if (aka == null) return null;
            if (aka.sync.length > 0) {
                aka.clear();
                return null;
            }
        }
        return new AkaSetup(sequence, prompt, offer, aka);
    }

    private static int minimumExpiration(WfcSip.SipMessage reply) {
        String value = reply.first("min-expires");
        if (!value.matches("[0-9]{1,5}")) return 0;
        int seconds = Integer.parseInt(value);
        return seconds <= 86400 ? seconds : 0;
    }

    private static WfcSip.SipMessage initialRequest(DatagramSocket socket, Registration reg, int sequence,
                                                    int expiration, String authorization) throws IOException {
        String branch = token();
        byte[] request = reg.packet("UDP", socket.getLocalPort(), branch, sequence, expiration, "", authorization);
        byte[] bytes = new byte[WfcSip.MAX_SIP];
        boolean proceeding = false;
        long stop = System.nanoTime() + 6_500_000_000L;
        for (int wait : new int[]{500, 1000, 2000, 3000}) {
            if (!proceeding) socket.send(new DatagramPacket(request, request.length));
            socket.setSoTimeout(wait);
            while (System.nanoTime() < stop) {
                DatagramPacket packet = new DatagramPacket(bytes, bytes.length);
                try {
                    socket.receive(packet);
                } catch (SocketTimeoutException timeout) {
                    break;
                }
                WfcSip.SipMessage reply = WfcSip.SipMessage.parseDatagram(packet.getData(), packet.getLength());
                if (!reply.matchesResponse(reg.callId, sequence, "REGISTER", branch)) continue;
                if (reply.code >= 200) return reply;
                proceeding = true;
            }
        }
        throw new SocketTimeoutException();
    }

    private static WfcSip.SipMessage protectedRequest(Socket socket, InputStream input, Registration reg, String verify,
                                                      int sequence, int nonceCount, int expiration) throws IOException {
        String branch = token();
        String authorization = reg.authorization(true, nonceCount, "");
        OutputStream out = socket.getOutputStream();
        out.write(reg.packet("TCP", socket.getLocalPort(), branch, sequence, expiration, verify, authorization));
        out.flush();
        for (int count = 0; count < 12; count++) {
            WfcSip.SipMessage reply = WfcSip.SipMessage.read(input);
            if (reply.matchesResponse(reg.callId, sequence, "REGISTER", branch) && reply.code >= 200) return reply;
        }
        throw new IOException("final response not received");
    }

    private static final class Registration {
        final Identity identity;
        final String host;
        final String callId = token() + "@zte-u30air";
        final String tag = token();
        final String contactUser;
        final String tcpContact;
        final String uri;
        final String offer;
        final String cnonce = token();
        String authRealm;
        String nonce;
        String opaque;
        String a1;
        boolean qop;

        Registration(Identity identity, InetAddress address, int portServer, int portClient,
                     int spiClient, int spiServer) {
            this.identity = identity;
            String ip = address.getHostAddress();
            host = WfcSip.formatHost(ip);
            contactUser = "sip:zte-" + tag + "@" + host + ":" + portServer;
            tcpContact = "sip:zte-" + tag + "@" + host + ":" + portClient + ";transport=tcp";
            uri = "sip:" + identity.domain;
            String security = ";spi-c=" + Integer.toUnsignedString(spiClient) +
                ";spi-s=" + Integer.toUnsignedString(spiServer) + ";port-c=" + portClient + ";port-s=" + portServer;
            offer = "ipsec-3gpp;prot=esp;mod=trans;alg=hmac-sha-1-96;ealg=aes-cbc" + security +
                ", ipsec-3gpp;prot=esp;mod=trans;alg=hmac-sha-1-96;ealg=null" + security +
                ", ipsec-3gpp;prot=esp;mod=trans;alg=hmac-md5-96;ealg=aes-cbc" + security +
                ", ipsec-3gpp;prot=esp;mod=trans;alg=hmac-md5-96;ealg=null" + security;
        }

        void setChallenge(String challenge, byte[] response) throws Exception {
            authRealm = WfcSip.param(challenge, "realm");
            nonce = WfcSip.param(challenge, "nonce");
            opaque = WfcSip.param(challenge, "opaque");
            String options = WfcSip.param(challenge, "qop");
            qop = !options.isEmpty();
            if (authRealm.isEmpty() || !nonce.matches("[a-zA-Z0-9+/=]+") ||
                    qop && !Arrays.asList(options.split("\\s*,\\s*")).contains("auth")) {
                throw new IOException("unsupported AKA challenge");
            }
            MessageDigest md5 = MessageDigest.getInstance("MD5");
            md5.update((identity.privateId + ":" + authRealm + ":").getBytes(StandardCharsets.US_ASCII));
            a1 = hex(md5.digest(response));
        }

        String authorization(boolean protectedTransport, int nonceCount, String sync) {
            String authorization = "Digest username=" + quoted(identity.privateId) + ",realm=" +
                quoted(nonceCount == 0 ? identity.domain : authRealm) + ",nonce=" + quoted(nonceCount == 0 ? "" : nonce) +
                ",uri=" + quoted(uri) + ",response=" + quoted(nonceCount == 0 ? "" : digest(nonceCount)) +
                ",algorithm=AKAv1-MD5,integrity-protected=" + quoted(protectedTransport ? "yes" : "no");
            if (nonceCount > 0) {
                if (qop) authorization += ",qop=auth,nc=" + nc(nonceCount) + ",cnonce=" + quoted(cnonce);
                if (!opaque.isEmpty()) authorization += ",opaque=" + quoted(opaque);
                if (!sync.isEmpty()) authorization += ",auts=" + quoted(sync);
            }
            return authorization;
        }

        byte[] packet(String transport, int port, String branch, int cseq, int expiration, String verify, String authorization) {
            String verification = verify.isEmpty() ? "" : "Security-Verify: " + verify + "\r\n";
            if (authorization.isEmpty()) authorization = authorization(false, 0, "");
            String activeContact = "TCP".equalsIgnoreCase(transport) ? tcpContact : contactUser;
            String contactLine = "<" + activeContact + ">;+sip.instance=" + quoted("<" + identity.instanceUrn + ">") +
                ";+g.3gpp.icsi-ref=" + quoted("urn%3Aurn-7%3A3gpp-service.ims.icsi.mmtel") + ";audio";
            String message = "REGISTER " + uri + " SIP/2.0\r\n" +
                "Via: SIP/2.0/" + transport + " " + host + ":" + port + ";branch=z9hG4bK" + branch + ";rport\r\n" +
                "Max-Forwards: 70\r\nFrom: <" + identity.publicId + ">;tag=" + tag + "\r\nTo: <" + identity.publicId +
                ">\r\nCall-ID: " + callId + "\r\nCSeq: " + cseq + " REGISTER\r\nContact: " + contactLine + "\r\n" +
                "Expires: " + expiration + "\r\nAuthorization: " + authorization + "\r\n" +
                "Allow: INVITE, ACK, CANCEL, BYE, UPDATE, PRACK, INFO, OPTIONS, NOTIFY, REFER\r\n" +
                "P-Access-Network-Info: IEEE-802.11\r\nSecurity-Client: " + offer + "\r\n" + verification +
                "Require: sec-agree\r\nProxy-Require: sec-agree\r\nSupported: sec-agree, path, 100rel, timer\r\n" +
                "User-Agent: ZTE-U30Air-WFC/1.0\r\nContent-Length: 0\r\n\r\n";
            return message.getBytes(StandardCharsets.US_ASCII);
        }

        private String digest(int count) {
            try {
                MessageDigest md5 = MessageDigest.getInstance("MD5");
                String a2 = hex(md5.digest(("REGISTER:" + uri).getBytes(StandardCharsets.US_ASCII)));
                String input = a1 + ":" + nonce + ":" + (qop ? nc(count) + ":" + cnonce + ":auth:" : "") + a2;
                return hex(md5.digest(input.getBytes(StandardCharsets.US_ASCII)));
            } catch (java.security.NoSuchAlgorithmException impossible) {
                throw new IllegalStateException(impossible);
            }
        }
    }

    private static final class SecurityOffer {
        final int serverSpi;
        final int serverPort;
        final int serverClientSpi;
        final int serverClientPort;
        final boolean aes;
        final boolean md5Auth;
        final double quality;

        SecurityOffer(int serverSpi, int port, int serverClientSpi, int serverClientPort,
                      boolean aes, boolean md5Auth, double quality) {
            this.serverSpi = serverSpi;
            serverPort = port;
            this.serverClientSpi = serverClientSpi;
            this.serverClientPort = serverClientPort;
            this.aes = aes;
            this.md5Auth = md5Auth;
            this.quality = quality;
        }

        static SecurityOffer choose(List<String> headers) {
            SecurityOffer selected = null;
            for (String header : headers) {
                for (String option : WfcSip.splitHeader(header)) {
                    String mode = WfcSip.param(option, "mod");
                    String proto = WfcSip.param(option, "prot");
                    String alg = WfcSip.param(option, "alg");
                    String enc = WfcSip.param(option, "ealg");
                    boolean sha1 = alg.equalsIgnoreCase("hmac-sha-1-96");
                    boolean md5 = alg.equalsIgnoreCase("hmac-md5-96");
                    if (!option.trim().toLowerCase(Locale.ROOT).startsWith("ipsec-3gpp;") ||
                            (!sha1 && !md5) ||
                            (!mode.isEmpty() && !mode.equalsIgnoreCase("trans")) ||
                            (!proto.isEmpty() && !proto.equalsIgnoreCase("esp")) ||
                            (!enc.isEmpty() && !enc.equalsIgnoreCase("null") && !enc.equalsIgnoreCase("aes-cbc"))) continue;
                    try {
                        long spi = Long.parseLong(WfcSip.param(option, "spi-s"));
                        int port = Integer.parseInt(WfcSip.param(option, "port-s"));
                        int spiC = 0;
                        int portC = 0;
                        String rawSpiC = WfcSip.param(option, "spi-c");
                        String rawPortC = WfcSip.param(option, "port-c");
                        if (!rawSpiC.isEmpty()) {
                            long val = Long.parseLong(rawSpiC);
                            if (val >= 256 && val <= 0xffffffffL) spiC = (int) val;
                        }
                        if (!rawPortC.isEmpty()) {
                            int val = Integer.parseInt(rawPortC);
                            if (val >= 1 && val <= 65535) portC = val;
                        }
                        String rawQuality = WfcSip.param(option, "q");
                        double quality = rawQuality.isEmpty() ? 1 : Double.parseDouble(rawQuality);
                        if (spi < 256 || spi > 0xffffffffL || port < 1 || port > 65535 ||
                                !Double.isFinite(quality) || quality < 0 || quality > 1) continue;
                        if (selected == null || quality > selected.quality ||
                                (quality == selected.quality && enc.equalsIgnoreCase("aes-cbc") && !selected.aes)) {
                            selected = new SecurityOffer((int) spi, port, spiC, portC,
                                enc.equalsIgnoreCase("aes-cbc"), md5, quality);
                        }
                    } catch (NumberFormatException ignored) { }
                }
            }
            return selected;
        }

        IpSecTransform transform(Context context, InetAddress source, IpSecManager.SecurityParameterIndex spi,
                                 AkaKeys aka) throws Exception {
            byte[] key = md5Auth ? Arrays.copyOf(aka.integrity, 16) : Arrays.copyOf(aka.integrity, 20);
            try {
                String authAlgo = md5Auth ? IpSecAlgorithm.AUTH_HMAC_MD5 : IpSecAlgorithm.AUTH_HMAC_SHA1;
                IpSecTransform.Builder builder = new IpSecTransform.Builder(context)
                    .setAuthentication(new IpSecAlgorithm(authAlgo, key, 96));
                if (aes) builder.setEncryption(new IpSecAlgorithm(IpSecAlgorithm.CRYPT_AES_CBC, aka.cipher));
                return builder.buildTransportModeTransform(source, spi);
            } finally {
                Arrays.fill(key, (byte) 0);
            }
        }
    }

    static final class Identity {
        final boolean isim;
        final String privateId;
        final String publicId;
        final String domain;
        final String instanceUrn;

        Identity(boolean isim, String privateId, String publicId, String domain, String instanceUrn) {
            this.isim = isim;
            this.privateId = privateId;
            this.publicId = publicId;
            this.domain = domain;
            this.instanceUrn = instanceUrn;
        }
    }

    static Identity getIdentity(TelephonyManager phone, String imsi, String realm) {
        var channel = phone.iccOpenLogicalChannel(ISIM, 0);
        boolean isim = open(channel);
        String domain = "";
        String privateId = "";
        String publicId = "";
        if (isim) {
            int logical = channel.getChannel();
            try {
                domain = readIdentityFile(phone, logical, "6F03", 0);
                privateId = readIdentityFile(phone, logical, "6F02", 0);
                for (int record = 1; record <= 5 && publicId.isEmpty(); record++) {
                    String value = readIdentityFile(phone, logical, "6F04", record);
                    if (value.matches("sip:[a-zA-Z0-9_.+@;=:-]+")) publicId = value;
                }
            } finally {
                phone.iccCloseLogicalChannel(logical);
            }
        }
        if (!domain.matches("[a-zA-Z0-9.-]+")) domain = "ims." + realm + ".3gppnetwork.org";
        boolean useISIM = isim && privateId.matches("[a-zA-Z0-9_.+@-]+");
        if (!useISIM) privateId = imsi + "@" + domain;
        if (publicId.isEmpty()) publicId = "sip:" + privateId;
        String instanceUrn = "urn:uuid:" + UUID.nameUUIDFromBytes(privateId.getBytes(StandardCharsets.UTF_8));
        try {
            String imei = phone.getImei();
            if (imei != null && imei.matches("[0-9]{15}")) {
                instanceUrn = "urn:gsma:imei:" + imei.substring(0, 8) + "-" + imei.substring(8, 14) + "-0";
            }
        } catch (Throwable ignored) { }
        return new Identity(useISIM, privateId, publicId, domain, instanceUrn);
    }

    static String smsIdentity(TelephonyManager phone) {
        for (String aid : new String[]{ISIM, USIM}) {
            try {
                var application = phone.iccOpenLogicalChannel(aid, 0);
                if (!open(application)) continue;
                int channel = application.getChannel();
                try {
                    // EF_PSISMSC lives under DF_TELECOM.
                    if (transmit(phone, channel, 0xa4, 8, 4, 2, "7F10").length == 0) continue;
                    String value = readIdentityFile(phone, channel, "6FE5", 1);
                    if (value.matches("(?i)(sip|sips|tel):[a-zA-Z0-9_.+@;=:\\[\\]%-]{3,235}")) return value;
                } finally {
                    phone.iccCloseLogicalChannel(channel);
                }
            } catch (RuntimeException unavailable) {
                // EF_PSISMSC is optional.
            }
        }
        return "";
    }

    private static String readIdentityFile(TelephonyManager phone, int channel, String file, int record) {
        byte[] fcp = transmit(phone, channel, 0xa4, 0, 4, 2, file);
        if (fcp.length < 4 || fcp[0] != 0x62) return "";
        int size = 0;
        for (int i = fcp[1] == (byte) 0x81 ? 3 : 2; i + 2 <= fcp.length; ) {
            int type = fcp[i++] & 255;
            int length = fcp[i++] & 255;
            if (i + length > fcp.length) return "";
            if (record != 0 && type == 0x82 && length >= 5) size = ((fcp[i + 2] & 255) << 8) | (fcp[i + 3] & 255);
            if (record == 0 && type == 0x80 && length == 1) size = fcp[i] & 255;
            if (record == 0 && type == 0x80 && length == 2) size = ((fcp[i] & 255) << 8) | (fcp[i + 1] & 255);
            i += length;
        }
        if (size <= 0 || size > 255) return "";
        byte[] data = transmit(phone, channel, record == 0 ? 0xb0 : 0xb2, record, record == 0 ? 0 : 4, size, "");
        for (int i = 0; i + 2 <= data.length; ) {
            int type = data[i++] & 255;
            int length = data[i++] & 255;
            if (length == 0x81 && i < data.length) length = data[i++] & 255;
            if (type == 255 || i + length > data.length) return "";
            if (type == 0x80 && length > 0) return new String(data, i, length, StandardCharsets.UTF_8);
            i += length;
        }
        return "";
    }

    static final class AkaKeys {
        final byte[] response;
        final byte[] cipher;
        final byte[] integrity;
        final byte[] sync;

        AkaKeys(byte[] result) {
            if (result.length == 16 && result[0] == (byte) 0xdc && result[1] == 14) {
                sync = Arrays.copyOfRange(result, 2, 16);
                response = cipher = integrity = new byte[0];
                return;
            }
            if (result.length < 40 || result[0] != (byte) 0xdb) throw new IllegalArgumentException();
            int length = result[1] & 255;
            int ck = length + 2;
            int ik = ck + 17;
            if (length < 4 || length > 16 || ik + 17 > result.length || result[ck] != 16 || result[ik] != 16) {
                throw new IllegalArgumentException();
            }
            response = Arrays.copyOfRange(result, 2, ck);
            cipher = Arrays.copyOfRange(result, ck + 1, ik);
            integrity = Arrays.copyOfRange(result, ik + 1, ik + 17);
            sync = new byte[0];
        }

        void clear() {
            Arrays.fill(response, (byte) 0);
            Arrays.fill(cipher, (byte) 0);
            Arrays.fill(integrity, (byte) 0);
            Arrays.fill(sync, (byte) 0);
        }
    }

    static AkaKeys authenticate(TelephonyManager phone, boolean isim, byte[] nonce) {
        byte[] data = new byte[34];
        data[0] = data[17] = 16;
        System.arraycopy(nonce, 0, data, 1, 16);
        System.arraycopy(nonce, 16, data, 18, 16);
        byte[] raw = new byte[0];
        try {
            if (!isim) {
                String response = phone.getIccAuthentication(TelephonyManager.APPTYPE_USIM,
                    TelephonyManager.AUTHTYPE_EAP_AKA, Base64.getEncoder().encodeToString(data));
                if (response != null && !response.isEmpty()) raw = Base64.getDecoder().decode(response);
            }
            if (raw.length == 0) {
                var channel = phone.iccOpenLogicalChannel(isim ? ISIM : USIM, 0);
                if (!open(channel)) return null;
                try {
                    raw = transmit(phone, channel.getChannel(), 0x88, 0, 0x81, data.length, hex(data));
                } finally {
                    phone.iccCloseLogicalChannel(channel.getChannel());
                }
            }
            if (raw.length == 0) return null;
            return raw[0] == (byte) 0xdb || raw[0] == (byte) 0xdc ? new AkaKeys(raw) : null;
        } finally {
            Arrays.fill(data, (byte) 0);
            Arrays.fill(raw, (byte) 0);
        }
    }

    private static boolean open(IccOpenLogicalChannelResponse channel) {
        return channel != null && channel.getStatus() == IccOpenLogicalChannelResponse.STATUS_NO_ERROR && channel.getChannel() > 0;
    }

    private static byte[] transmit(TelephonyManager phone, int channel, int command, int p1, int p2, int length, String data) {
        String reply = phone.iccTransmitApduLogicalChannel(channel, 0, command, p1, p2, length, data);
        for (int step = 0; step < 2 && reply != null && reply.length() >= 4; step++) {
            String status = reply.substring(reply.length() - 4).toLowerCase(Locale.ROOT);
            if (status.equals("9000")) return unhex(reply.substring(0, reply.length() - 4));
            if (!status.startsWith("61") && !status.startsWith("9f")) break;
            reply = phone.iccTransmitApduLogicalChannel(channel, 0, 0xc0, 0, 0, Integer.parseInt(status.substring(2), 16), "");
        }
        return new byte[0];
    }

    private static String quoted(String text) {
        return "\"" + text.replace("\\", "\\\\").replace("\"", "\\\"") + "\"";
    }

    private static String token() { return UUID.randomUUID().toString().replace("-", ""); }
    private static String nc(int count) { return String.format(Locale.ROOT, "%08x", count); }

    private static String hex(byte[] data) {
        char[] text = new char[data.length * 2];
        for (int i = 0; i < data.length; i++) {
            text[2 * i] = HEX[(data[i] & 255) >> 4];
            text[2 * i + 1] = HEX[data[i] & 15];
        }
        return new String(text);
    }

    private static byte[] unhex(String text) {
        byte[] data = new byte[text.length() / 2];
        for (int i = 0; i < data.length; i++) data[i] = (byte) Integer.parseInt(text.substring(i * 2, i * 2 + 2), 16);
        return data;
    }
}
