package dev.zte.u30air;

import android.content.Context;
import android.net.IpSecAlgorithm;
import android.net.IpSecManager;
import android.net.IpSecTransform;
import android.telephony.IccOpenLogicalChannelResponse;
import android.telephony.TelephonyManager;
import java.io.BufferedInputStream;
import java.io.ByteArrayOutputStream;
import java.io.EOFException;
import java.io.IOException;
import java.io.InputStream;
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
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.UUID;

final class WfcIms {
    private static final int SIP_PORT = 5060;
    private static final int EXPIRES = 3600;
    private static final String ISIM = "A0000000871004";
    private static final String USIM = "A0000000871002";
    private static final int MAX_SIP = 16384;
    private static final char[] HEX = "0123456789abcdef".toCharArray();

    // The callers open a route only to the P-CSCF advertised by this SWu tunnel.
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
            SipReply prompt = initialRequest(initial, reg, sequence, expiration, "");
            if (prompt.code == 423) {
                expiration = minimumExpiration(prompt);
                if (expiration < EXPIRES) return;
                prompt = initialRequest(initial, reg, ++sequence, expiration, "");
            }
            System.out.println("ims-initial " + prompt.code);
            if (prompt.code != 401) return;
            String authenticate = prompt.first("www-authenticate");
            String algorithm = param(authenticate, "algorithm");
            String nonce = param(authenticate, "nonce");
            if (!algorithm.equalsIgnoreCase("AKAv1-MD5") || nonce.isEmpty()) return;
            SecurityOffer offer = SecurityOffer.choose(prompt.values("security-server"));
            if (offer == null) return;

            byte[] challenge = Base64.getDecoder().decode(nonce);
            if (challenge.length < 32 || challenge.length > 768) return;
            AkaKeys aka = authenticate(phone, id.isim, challenge);
            if (aka == null) return;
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
                if (prompt.code != 401) return;
                authenticate = prompt.first("www-authenticate");
                nonce = param(authenticate, "nonce");
                if (!param(authenticate, "algorithm").equalsIgnoreCase("AKAv1-MD5") || nonce.equals(previous)) return;
                challenge = Base64.getDecoder().decode(nonce);
                if (challenge.length < 32 || challenge.length > 768) return;
                offer = SecurityOffer.choose(prompt.values("security-server"));
                if (offer == null) return;
                aka = authenticate(phone, id.isim, challenge);
                if (aka == null) return;
                if (aka.sync.length > 0) {
                    aka.clear();
                    return;
                }
            }
            System.out.println("ims-aka");
            try {
                reg.setChallenge(authenticate, aka.response);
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
                    SipReply registered = protectedRequest(client, input, reg, verify, ++sequence, 1, expiration);
                    System.out.println("ims-register " + registered.code);
                    if (registered.code == 200) {
                        System.out.println("ims-binding " + (registered.values("contact").stream()
                            .anyMatch(contact -> contact.contains(reg.contact)) ? 1 : 0));
                        SipReply removed = protectedRequest(client, input, reg, verify, ++sequence, 2, 0);
                        System.out.println("ims-deregister " + removed.code);
                    }
                }
            } finally {
                aka.clear();
            }
        }
    }

    private static int minimumExpiration(SipReply reply) {
        String value = reply.first("min-expires");
        if (!value.matches("[0-9]{1,5}")) return 0;
        int seconds = Integer.parseInt(value);
        return seconds <= 86400 ? seconds : 0;
    }

    private static SipReply initialRequest(DatagramSocket socket, Registration reg, int sequence,
                                           int expiration, String authorization) throws IOException {
        String branch = token();
        byte[] request = reg.packet("UDP", socket.getLocalPort(), branch, sequence, expiration, "", authorization);
        byte[] bytes = new byte[MAX_SIP];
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
                SipReply reply = SipReply.parse(new String(packet.getData(), 0, packet.getLength(), StandardCharsets.US_ASCII));
                if (!reply.matches(reg.callId, sequence, branch)) continue;
                if (reply.code >= 200) return reply;
                proceeding = true;
            }
        }
        throw new SocketTimeoutException();
    }

    private static SipReply protectedRequest(Socket socket, InputStream input, Registration reg, String verify,
                                             int sequence, int nonceCount, int expiration) throws IOException {
        String branch = token();
        String authorization = reg.authorization(true, nonceCount, "");
        socket.getOutputStream().write(reg.packet("TCP", socket.getLocalPort(), branch, sequence, expiration, verify, authorization));
        for (int count = 0; count < 12; count++) {
            SipReply reply = SipReply.read(input);
            if (reply.matches(reg.callId, sequence, branch) && reply.code >= 200) return reply;
        }
        throw new IOException("final response not received");
    }

    private static final class Registration {
        final Identity identity;
        final String host;
        final String callId = token() + "@zte-u30air";
        final String tag = token();
        final String contact;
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
            host = ip.indexOf(':') >= 0 ? "[" + ip + "]" : ip;
            contact = "sip:zte-" + tag + "@" + host + ":" + portServer;
            uri = "sip:" + identity.domain;
            String security = ";spi-c=" + Integer.toUnsignedString(spiClient) +
                ";spi-s=" + Integer.toUnsignedString(spiServer) + ";port-c=" + portClient + ";port-s=" + portServer;
            offer = "ipsec-3gpp;prot=esp;mod=trans;alg=hmac-sha-1-96;ealg=aes-cbc" + security +
                ", ipsec-3gpp;prot=esp;mod=trans;alg=hmac-sha-1-96;ealg=null" + security;
        }

        void setChallenge(String challenge, byte[] response) throws Exception {
            authRealm = param(challenge, "realm");
            nonce = param(challenge, "nonce");
            opaque = param(challenge, "opaque");
            String options = param(challenge, "qop");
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
            String message = "REGISTER " + uri + " SIP/2.0\r\n" +
                "Via: SIP/2.0/" + transport + " " + host + ":" + port + ";branch=z9hG4bK" + branch + ";rport\r\n" +
                "Max-Forwards: 70\r\nFrom: <" + identity.publicId + ">;tag=" + tag + "\r\nTo: <" + identity.publicId +
                ">\r\nCall-ID: " + callId + "\r\nCSeq: " + cseq + " REGISTER\r\nContact: <" + contact + ">\r\n" +
                "Expires: " + expiration + "\r\nAuthorization: " + authorization + "\r\n" +
                "P-Access-Network-Info: IEEE-802.11\r\nSecurity-Client: " + offer + "\r\n" + verification +
                "Require: sec-agree\r\nProxy-Require: sec-agree\r\nSupported: sec-agree, path\r\nContent-Length: 0\r\n\r\n";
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
        final boolean aes;
        final double quality;

        SecurityOffer(int serverSpi, int port, boolean aes, double quality) {
            this.serverSpi = serverSpi;
            serverPort = port;
            this.aes = aes;
            this.quality = quality;
        }

        static SecurityOffer choose(List<String> headers) {
            SecurityOffer selected = null;
            for (String header : headers) {
                for (String option : splitHeader(header)) {
                    String mode = param(option, "mod");
                    String proto = param(option, "prot");
                    String enc = param(option, "ealg");
                    if (!option.trim().toLowerCase(Locale.ROOT).startsWith("ipsec-3gpp;") ||
                            !param(option, "alg").equalsIgnoreCase("hmac-sha-1-96") ||
                            (!mode.isEmpty() && !mode.equalsIgnoreCase("trans")) ||
                            (!proto.isEmpty() && !proto.equalsIgnoreCase("esp")) ||
                            (!enc.isEmpty() && !enc.equalsIgnoreCase("null") && !enc.equalsIgnoreCase("aes-cbc"))) continue;
                    try {
                        long spi = Long.parseLong(param(option, "spi-s"));
                        int port = Integer.parseInt(param(option, "port-s"));
                        String rawQuality = param(option, "q");
                        double quality = rawQuality.isEmpty() ? 1 : Double.parseDouble(rawQuality);
                        if (spi < 256 || spi > 0xffffffffL || port < 1 || port > 65535 ||
                                !Double.isFinite(quality) || quality < 0 || quality > 1) continue;
                        if (selected == null || quality > selected.quality) {
                            selected = new SecurityOffer((int) spi, port, enc.equalsIgnoreCase("aes-cbc"), quality);
                        }
                    } catch (NumberFormatException ignored) { }
                }
            }
            return selected;
        }

        IpSecTransform transform(Context context, InetAddress source, IpSecManager.SecurityParameterIndex spi,
                                 AkaKeys aka) throws Exception {
            byte[] key = Arrays.copyOf(aka.integrity, 20);
            try {
                IpSecTransform.Builder builder = new IpSecTransform.Builder(context)
                    .setAuthentication(new IpSecAlgorithm(IpSecAlgorithm.AUTH_HMAC_SHA1, key, 96));
                if (aes) builder.setEncryption(new IpSecAlgorithm(IpSecAlgorithm.CRYPT_AES_CBC, aka.cipher));
                return builder.buildTransportModeTransform(source, spi);
            } finally {
                Arrays.fill(key, (byte) 0);
            }
        }
    }

    private static final class SipReply {
        final int code;
        final Map<String, List<String>> headers;

        SipReply(int code, Map<String, List<String>> headers) {
            this.code = code;
            this.headers = headers;
        }

        String first(String name) {
            List<String> fields = values(name);
            return fields.isEmpty() ? "" : fields.get(0);
        }

        List<String> values(String name) {
            return headers.getOrDefault(name, List.of());
        }

        boolean matches(String call, int cseq, String branch) {
            return code >= 100 && first("call-id").equals(call) && first("cseq").equals(cseq + " REGISTER") &&
                param(first("via"), "branch").equals("z9hG4bK" + branch);
        }

        static SipReply parse(String block) {
            String[] lines = block.split("\r?\n");
            int code = 0;
            if (lines.length > 0 && lines[0].matches("SIP/2\\.0 [1-6][0-9]{2}.*")) {
                code = Integer.parseInt(lines[0].substring(8, 11));
            }
            Map<String, List<String>> headers = new LinkedHashMap<>();
            List<String> previous = null;
            for (int i = 1; i < lines.length; i++) {
                String line = lines[i];
                if (line.isEmpty()) break;
                if ((line.startsWith(" ") || line.startsWith("\t")) && previous != null) {
                    int last = previous.size() - 1;
                    previous.set(last, previous.get(last) + " " + line.trim());
                    continue;
                }
                int colon = line.indexOf(':');
                if (colon < 1) continue;
                String key = line.substring(0, colon).trim().toLowerCase(Locale.ROOT);
                switch (key) {
                    case "i": key = "call-id"; break;
                    case "m": key = "contact"; break;
                    case "l": key = "content-length"; break;
                    case "v": key = "via"; break;
                    default: break;
                }
                previous = headers.computeIfAbsent(key, k -> new ArrayList<>());
                previous.add(line.substring(colon + 1).trim());
            }
            return new SipReply(code, headers);
        }

        static SipReply read(InputStream input) throws IOException {
            ByteArrayOutputStream headers = new ByteArrayOutputStream();
            int suffix = 0;
            for (int next; headers.size() < MAX_SIP && (next = input.read()) != -1; ) {
                headers.write(next);
                suffix = (suffix << 8) | next;
                if (suffix != 0x0d0a0d0a) continue;
                SipReply result = parse(headers.toString(StandardCharsets.US_ASCII.name()).stripLeading());
                String content = result.first("content-length");
                int size = content.isEmpty() ? 0 : Integer.parseInt(content);
                if (size < 0 || size > MAX_SIP || input.readNBytes(size).length != size) throw new IOException("invalid SIP body");
                return result;
            }
            throw new EOFException("SIP connection closed or oversized message");
        }
    }

    private static final class Identity {
        final boolean isim;
        final String privateId;
        final String publicId;
        final String domain;

        Identity(boolean isim, String privateId, String publicId, String domain) {
            this.isim = isim;
            this.privateId = privateId;
            this.publicId = publicId;
            this.domain = domain;
        }
    }

    private static Identity getIdentity(TelephonyManager phone, String imsi, String realm) {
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
        return new Identity(useISIM, privateId, publicId, domain);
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

    private static final class AkaKeys {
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

    private static AkaKeys authenticate(TelephonyManager phone, boolean isim, byte[] nonce) {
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

    private static List<String> splitHeader(String header) {
        List<String> fields = new ArrayList<>();
        boolean inQuote = false;
        boolean escaped = false;
        int start = 0;
        for (int i = 0; i < header.length(); i++) {
            char c = header.charAt(i);
            if (escaped) {
                escaped = false;
            } else if (c == '\\' && inQuote) {
                escaped = true;
            } else if (c == '"') {
                inQuote = !inQuote;
            } else if (!inQuote && c == ',') {
                fields.add(header.substring(start, i));
                start = i + 1;
            }
        }
        fields.add(header.substring(start));
        return fields;
    }

    private static String param(String header, String name) {
        var match = java.util.regex.Pattern.compile("(?:^|[;, \\t])" + name +
            "[ \\t]*=[ \\t]*(?:\"([^\"\\r\\n]*)\"|([^;, \\t]+))", java.util.regex.Pattern.CASE_INSENSITIVE).matcher(header);
        if (!match.find()) return "";
        return match.group(1) == null ? match.group(2) : match.group(1);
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
