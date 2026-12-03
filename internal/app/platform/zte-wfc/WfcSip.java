package dev.zte.u30air;

import java.io.ByteArrayOutputStream;
import java.io.EOFException;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

final class WfcSip {
    static final int MAX_SIP = 65536;
    private static final Pattern RESPONSE_LINE = Pattern.compile("SIP/2\\.0 ([1-6][0-9]{2})(?:[ \\t]+(.*))?");
    private static final Pattern REQUEST_LINE = Pattern.compile("([A-Z]+)[ \\t]+([^ \\t]+)[ \\t]+SIP/2\\.0");

    static final class SipMessage {
        final boolean isRequest;
        final String method;
        final String requestUri;
        final int code;
        final String reason;
        final Map<String, List<String>> headers;
        final byte[] body;

        SipMessage(boolean isRequest, String method, String requestUri, int code, String reason,
                   Map<String, List<String>> headers, byte[] body) {
            this.isRequest = isRequest;
            this.method = method == null ? "" : method;
            this.requestUri = requestUri == null ? "" : requestUri;
            this.code = code;
            this.reason = reason == null ? "" : reason;
            this.headers = headers;
            this.body = body == null ? new byte[0] : body;
        }

        String first(String name) {
            List<String> list = values(name);
            return list.isEmpty() ? "" : list.get(0);
        }

        List<String> values(String name) {
            return headers.getOrDefault(name.toLowerCase(Locale.ROOT), List.of());
        }

        String bodyText() {
            return new String(body, StandardCharsets.UTF_8);
        }

        int cseqNumber() {
            String[] parts = first("cseq").trim().split("\\s+");
            if (parts.length < 1) return 0;
            try {
                return Integer.parseInt(parts[0]);
            } catch (NumberFormatException ignored) {
                return 0;
            }
        }

        String cseqMethod() {
            String[] parts = first("cseq").trim().split("\\s+");
            return parts.length >= 2 ? parts[1].toUpperCase(Locale.ROOT) : "";
        }

        boolean matchesResponse(String callId, int cseq, String cseqMethod, String branch) {
            return !isRequest && code >= 100 &&
                first("call-id").equals(callId) &&
                cseqNumber() == cseq &&
                cseqMethod().equalsIgnoreCase(cseqMethod) &&
                param(first("via"), "branch").equals("z9hG4bK" + branch);
        }

        static SipMessage parse(String rawHeaders, byte[] body) {
            String[] lines = rawHeaders.split("\r?\n");
            boolean isRequest = false;
            String method = "";
            String uri = "";
            int code = 0;
            String reason = "";
            if (lines.length > 0) {
                String start = lines[0].trim();
                Matcher resp = RESPONSE_LINE.matcher(start);
                if (resp.matches()) {
                    code = Integer.parseInt(resp.group(1));
                    reason = resp.group(2) == null ? "" : resp.group(2).trim();
                } else {
                    Matcher req = REQUEST_LINE.matcher(start);
                    if (req.matches()) {
                        isRequest = true;
                        method = req.group(1).toUpperCase(Locale.ROOT);
                        uri = req.group(2);
                    }
                }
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
                String key = canonicalHeader(line.substring(0, colon).trim().toLowerCase(Locale.ROOT));
                previous = headers.computeIfAbsent(key, k -> new ArrayList<>());
                previous.add(line.substring(colon + 1).trim());
            }
            return new SipMessage(isRequest, method, uri, code, reason, headers, body);
        }

        static SipMessage parseDatagram(byte[] packet, int length) {
            String text = new String(packet, 0, length, StandardCharsets.US_ASCII);
            int sep = text.indexOf("\r\n\r\n");
            int sepLen = 4;
            if (sep < 0) {
                sep = text.indexOf("\n\n");
                sepLen = 2;
            }
            if (sep < 0) {
                return parse(text, new byte[0]);
            }
            String headerText = text.substring(0, sep);
            int bodyOffset = sep + sepLen;
            byte[] body = new byte[Math.max(0, length - bodyOffset)];
            System.arraycopy(packet, bodyOffset, body, 0, body.length);
            return parse(headerText, body);
        }

        static SipMessage read(InputStream input) throws IOException {
            ByteArrayOutputStream headers = new ByteArrayOutputStream();
            int suffix = 0;
            while (headers.size() < MAX_SIP) {
                int next = input.read();
                if (next == -1) {
                    throw new EOFException("SIP connection closed");
                }
                // Skip leading CRLF TCP keepalives between SIP messages.
                if (headers.size() == 0 && (next == '\r' || next == '\n')) {
                    continue;
                }
                headers.write(next);
                suffix = (suffix << 8) | next;
                if (suffix != 0x0d0a0d0a) continue;
                String raw = headers.toString(StandardCharsets.US_ASCII);
                SipMessage parsed = parse(raw, new byte[0]);
                String content = parsed.first("content-length");
                int size = 0;
                if (!content.isEmpty()) {
                    try {
                        size = Integer.parseInt(content.trim());
                    } catch (NumberFormatException invalid) {
                        throw new IOException("invalid SIP Content-Length");
                    }
                }
                if (size < 0 || size > MAX_SIP) throw new IOException("invalid SIP body size");
                byte[] body = new byte[size];
                int read = 0;
                while (read < size) {
                    int n = input.read(body, read, size - read);
                    if (n < 0) throw new EOFException("truncated SIP body");
                    read += n;
                }
                return new SipMessage(parsed.isRequest, parsed.method, parsed.requestUri,
                    parsed.code, parsed.reason, parsed.headers, body);
            }
            throw new IOException("oversized SIP header");
        }

        private static String canonicalHeader(String key) {
            switch (key) {
                case "i": return "call-id";
                case "m": return "contact";
                case "l": return "content-length";
                case "v": return "via";
                case "f": return "from";
                case "t": return "to";
                case "c": return "content-type";
                case "k": return "supported";
                case "s": return "subject";
                case "o": return "event";
                default: return key;
            }
        }
    }

    static List<String> splitHeader(String header) {
        List<String> fields = new ArrayList<>();
        if (header == null || header.isEmpty()) return fields;
        boolean inQuote = false;
        boolean escaped = false;
        boolean inAngle = false;
        int start = 0;
        for (int i = 0; i < header.length(); i++) {
            char c = header.charAt(i);
            if (escaped) {
                escaped = false;
            } else if (c == '\\' && inQuote) {
                escaped = true;
            } else if (c == '"') {
                inQuote = !inQuote;
            } else if (!inQuote && c == '<') {
                inAngle = true;
            } else if (!inQuote && c == '>') {
                inAngle = false;
            } else if (!inQuote && !inAngle && c == ',') {
                String part = header.substring(start, i).trim();
                if (!part.isEmpty()) fields.add(part);
                start = i + 1;
            }
        }
        String tail = header.substring(start).trim();
        if (!tail.isEmpty()) fields.add(tail);
        return fields;
    }

    static List<String> splitAllHeaders(List<String> headers) {
        List<String> out = new ArrayList<>();
        for (String h : headers) {
            out.addAll(splitHeader(h));
        }
        return out;
    }

    static String param(String header, String name) {
        if (header == null || header.isEmpty()) return "";
        Matcher match = Pattern.compile("(?:^|[;, \\t])" + Pattern.quote(name) +
            "[ \\t]*=[ \\t]*(?:\"([^\"\\r\\n]*)\"|([^;, \\t>]+))", Pattern.CASE_INSENSITIVE).matcher(header);
        if (!match.find()) return "";
        return match.group(1) == null ? match.group(2) : match.group(1);
    }

    static boolean hasToken(List<String> headers, String token) {
        for (String item : splitAllHeaders(headers)) {
            if (item.trim().equalsIgnoreCase(token)) return true;
        }
        return false;
    }

    static String extractUri(String header) {
        if (header == null) return "";
        int lt = header.indexOf('<');
        int gt = lt >= 0 ? header.indexOf('>', lt + 1) : -1;
        if (lt >= 0 && gt > lt) {
            return header.substring(lt + 1, gt).trim();
        }
        int semi = header.indexOf(';');
        String trimmed = (semi >= 0 ? header.substring(0, semi) : header).trim();
        if (trimmed.startsWith("sip:") || trimmed.startsWith("sips:") || trimmed.startsWith("tel:")) {
            return trimmed;
        }
        return "";
    }

    static String extractNumber(String header) {
        String uri = extractUri(header);
        if (uri.isEmpty()) return "";
        String user = uri;
        if (user.startsWith("tel:")) {
            user = user.substring(4);
        } else if (user.startsWith("sip:") || user.startsWith("sips:")) {
            user = user.substring(user.indexOf(':') + 1);
            int at = user.indexOf('@');
            if (at >= 0) user = user.substring(0, at);
        }
        int semi = user.indexOf(';');
        if (semi >= 0) user = user.substring(0, semi);
        user = user.trim();
        if (user.equalsIgnoreCase("anonymous") || user.equalsIgnoreCase("unavailable") || user.equalsIgnoreCase("unknown")) {
            return "";
        }
        StringBuilder cleaned = new StringBuilder();
        for (int i = 0; i < user.length(); i++) {
            char c = user.charAt(i);
            if ((c >= '0' && c <= '9') || (c == '+' && cleaned.length() == 0)) {
                cleaned.append(c);
            }
        }
        String result = cleaned.toString();
        return result.equals("+") ? "" : result;
    }

    static String withToTag(String toHeader, String tag) {
        if (!param(toHeader, "tag").isEmpty()) return toHeader;
        return toHeader + ";tag=" + tag;
    }

    static String formatHost(String ip) {
        return ip.indexOf(':') >= 0 && !ip.startsWith("[") ? "[" + ip + "]" : ip;
    }

    static String buildResponse(SipMessage req, int code, String reason, String toTag,
                                String contact, List<String> extraHeaders, byte[] sdpBody) {
        StringBuilder sb = new StringBuilder();
        sb.append("SIP/2.0 ").append(code).append(' ').append(reason).append("\r\n");
        for (String via : req.values("via")) {
            sb.append("Via: ").append(via).append("\r\n");
        }
        for (String rr : req.values("record-route")) {
            sb.append("Record-Route: ").append(rr).append("\r\n");
        }
        sb.append("From: ").append(req.first("from")).append("\r\n");
        String to = req.first("to");
        if (toTag != null && !toTag.isEmpty() && code > 100) {
            to = withToTag(to, toTag);
        }
        sb.append("To: ").append(to).append("\r\n");
        sb.append("Call-ID: ").append(req.first("call-id")).append("\r\n");
        sb.append("CSeq: ").append(req.first("cseq")).append("\r\n");
        if (contact != null && !contact.isEmpty()) {
            sb.append("Contact: <").append(contact).append(">\r\n");
        }
        if (extraHeaders != null) {
            for (String h : extraHeaders) {
                sb.append(h).append("\r\n");
            }
        }
        if (sdpBody != null && sdpBody.length > 0) {
            sb.append("Content-Type: application/sdp\r\n");
            sb.append("Content-Length: ").append(sdpBody.length).append("\r\n\r\n");
            sb.append(new String(sdpBody, StandardCharsets.US_ASCII));
        } else {
            sb.append("Content-Length: 0\r\n\r\n");
        }
        return sb.toString();
    }

    static final class CodecSpec {
        final int pt;
        final String name; // AMR-WB, AMR, PCMU, PCMA, telephone-event
        final int clockRate;
        final boolean octetAligned;
        final String fmtp;

        CodecSpec(int pt, String name, int clockRate, boolean octetAligned, String fmtp) {
            this.pt = pt;
            this.name = name;
            this.clockRate = clockRate;
            this.octetAligned = octetAligned;
            this.fmtp = fmtp == null ? "" : fmtp;
        }
    }

    static final class SdpSession {
        String connectionIp = "";
        int audioPort = 0;
        int rtcpPort = 0;
        String proto = "RTP/AVP";
        String direction = "sendrecv";
        int ptime = 20;
        final List<CodecSpec> codecs = new ArrayList<>();
        boolean hasPrecondition = false;
        String preconditionDesLocal = "";
        String preconditionDesRemote = "";

        static SdpSession parse(String sdpText) {
            SdpSession s = new SdpSession();
            if (sdpText == null || sdpText.isEmpty()) return s;
            String sessionConn = "";
            boolean inAudio = false;
            List<Integer> pts = new ArrayList<>();
            Map<Integer, String> rtpmaps = new LinkedHashMap<>();
            Map<Integer, String> fmtps = new LinkedHashMap<>();

            for (String rawLine : sdpText.split("\r?\n")) {
                String line = rawLine.trim();
                if (line.length() < 2 || line.charAt(1) != '=') continue;
                char type = line.charAt(0);
                String val = line.substring(2).trim();
                if (type == 'c') {
                    String[] parts = val.split("\\s+");
                    if (parts.length >= 3) {
                        String addr = parts[2];
                        int slash = addr.indexOf('/');
                        if (slash > 0) addr = addr.substring(0, slash);
                        if (inAudio) s.connectionIp = addr;
                        else sessionConn = addr;
                    }
                } else if (type == 'm') {
                    String[] parts = val.split("\\s+");
                    inAudio = parts.length >= 4 && parts[0].equalsIgnoreCase("audio");
                    if (inAudio) {
                        try {
                            String portPart = parts[1];
                            int slash = portPart.indexOf('/');
                            if (slash > 0) portPart = portPart.substring(0, slash);
                            s.audioPort = Integer.parseInt(portPart);
                        } catch (NumberFormatException ignored) {
                            s.audioPort = 0;
                        }
                        s.proto = parts[2];
                        pts.clear();
                        for (int i = 3; i < parts.length; i++) {
                            try {
                                pts.add(Integer.parseInt(parts[i]));
                            } catch (NumberFormatException ignored) { }
                        }
                    }
                } else if (inAudio && type == 'a') {
                    if (val.startsWith("rtpmap:")) {
                        String rest = val.substring(7).trim();
                        int sp = rest.indexOf(' ');
                        if (sp > 0) {
                            try {
                                int pt = Integer.parseInt(rest.substring(0, sp).trim());
                                rtpmaps.put(pt, rest.substring(sp + 1).trim());
                            } catch (NumberFormatException ignored) { }
                        }
                    } else if (val.startsWith("fmtp:")) {
                        String rest = val.substring(5).trim();
                        int sp = rest.indexOf(' ');
                        if (sp > 0) {
                            try {
                                int pt = Integer.parseInt(rest.substring(0, sp).trim());
                                fmtps.put(pt, rest.substring(sp + 1).trim());
                            } catch (NumberFormatException ignored) { }
                        }
                    } else if (val.startsWith("rtcp:")) {
                        String[] parts = val.substring(5).trim().split("\\s+");
                        if (parts.length >= 1) {
                            try {
                                s.rtcpPort = Integer.parseInt(parts[0]);
                            } catch (NumberFormatException ignored) { }
                        }
                    } else if (val.startsWith("ptime:")) {
                        try {
                            s.ptime = Integer.parseInt(val.substring(6).trim());
                        } catch (NumberFormatException ignored) { }
                    } else if (val.equals("sendrecv") || val.equals("sendonly") ||
                               val.equals("recvonly") || val.equals("inactive")) {
                        s.direction = val;
                    } else if (val.startsWith("des:qos ")) {
                        s.hasPrecondition = true;
                        if (val.contains(" local ")) s.preconditionDesLocal = val;
                        if (val.contains(" remote ")) s.preconditionDesRemote = val;
                    } else if (val.startsWith("curr:qos ")) {
                        s.hasPrecondition = true;
                    }
                }
            }
            if (s.connectionIp.isEmpty()) s.connectionIp = sessionConn;
            if (s.rtcpPort == 0 && s.audioPort > 0) s.rtcpPort = s.audioPort + 1;
            for (int pt : pts) {
                String map = rtpmaps.get(pt);
                String name = "";
                int rate = 8000;
                if (map != null) {
                    String[] mp = map.split("/");
                    name = mp[0];
                    if (mp.length >= 2) {
                        try { rate = Integer.parseInt(mp[1]); } catch (NumberFormatException ignored) { }
                    }
                } else if (pt == 0) {
                    name = "PCMU";
                    rate = 8000;
                } else if (pt == 8) {
                    name = "PCMA";
                    rate = 8000;
                }
                if (name.isEmpty()) continue;
                String fmtp = fmtps.getOrDefault(pt, "");
                boolean octetAligned = paramEquals(fmtp, "octet-align", "1");
                s.codecs.add(new CodecSpec(pt, canonicalCodecName(name), rate, octetAligned, fmtp));
            }
            return s;
        }

        static String canonicalCodecName(String name) {
            if (name.equalsIgnoreCase("AMR-WB")) return "AMR-WB";
            if (name.equalsIgnoreCase("AMR")) return "AMR";
            if (name.equalsIgnoreCase("PCMU")) return "PCMU";
            if (name.equalsIgnoreCase("PCMA")) return "PCMA";
            if (name.equalsIgnoreCase("telephone-event")) return "telephone-event";
            return name;
        }

        private static boolean paramEquals(String fmtp, String key, String value) {
            if (fmtp == null || fmtp.isEmpty()) return false;
            for (String item : fmtp.split(";")) {
                String[] kv = item.trim().split("=", 2);
                if (kv.length == 2 && kv[0].trim().equalsIgnoreCase(key) && kv[1].trim().equals(value)) {
                    return true;
                }
            }
            return false;
        }

        static byte[] buildOffer(String localIp, int rtpPort, int rtcpPort, boolean hasAmrWb, boolean hasAmrNb) {
            String family = localIp.indexOf(':') >= 0 ? "IP6" : "IP4";
            StringBuilder m = new StringBuilder();
            StringBuilder a = new StringBuilder();
            List<Integer> pts = new ArrayList<>();
            if (hasAmrWb) {
                pts.add(96);
                a.append("a=rtpmap:96 AMR-WB/16000\r\n");
                a.append("a=fmtp:96 mode-change-capability=2;max-red=220\r\n");
                pts.add(97);
                a.append("a=rtpmap:97 AMR-WB/16000\r\n");
                a.append("a=fmtp:97 octet-align=1;mode-change-capability=2;max-red=220\r\n");
            }
            if (hasAmrNb) {
                pts.add(98);
                a.append("a=rtpmap:98 AMR/8000\r\n");
                a.append("a=fmtp:98 mode-change-capability=2;max-red=220\r\n");
                pts.add(99);
                a.append("a=rtpmap:99 AMR/8000\r\n");
                a.append("a=fmtp:99 octet-align=1;mode-change-capability=2;max-red=220\r\n");
            }
            pts.add(0);
            a.append("a=rtpmap:0 PCMU/8000\r\n");
            pts.add(8);
            a.append("a=rtpmap:8 PCMA/8000\r\n");
            pts.add(101);
            a.append("a=rtpmap:101 telephone-event/8000\r\n");
            a.append("a=fmtp:101 0-15\r\n");
            if (hasAmrWb) {
                pts.add(102);
                a.append("a=rtpmap:102 telephone-event/16000\r\n");
                a.append("a=fmtp:102 0-15\r\n");
            }
            m.append("m=audio ").append(rtpPort).append(" RTP/AVP");
            for (int pt : pts) m.append(' ').append(pt);
            m.append("\r\n");
            String sid = String.valueOf(Math.abs(System.nanoTime() / 1000L));
            String sdp = "v=0\r\n" +
                "o=- " + sid + " " + sid + " IN " + family + " " + localIp + "\r\n" +
                "s=ZTE-U30Air-WFC\r\n" +
                "c=IN " + family + " " + localIp + "\r\n" +
                "t=0 0\r\n" +
                m +
                "a=rtcp:" + rtcpPort + "\r\n" +
                a +
                "a=ptime:20\r\n" +
                "a=maxptime:240\r\n" +
                "a=sendrecv\r\n";
            return sdp.getBytes(StandardCharsets.US_ASCII);
        }

        static final class NegotiatedMedia {
            final CodecSpec codec;
            final CodecSpec dtmf;
            final String remoteIp;
            final int remoteRtpPort;
            final int remoteRtcpPort;
            final String direction;
            final byte[] answerSdp;

            NegotiatedMedia(CodecSpec codec, CodecSpec dtmf, String remoteIp, int remoteRtpPort,
                            int remoteRtcpPort, String direction, byte[] answerSdp) {
                this.codec = codec;
                this.dtmf = dtmf;
                this.remoteIp = remoteIp;
                this.remoteRtpPort = remoteRtpPort;
                this.remoteRtcpPort = remoteRtcpPort;
                this.direction = direction;
                this.answerSdp = answerSdp;
            }
        }

        static NegotiatedMedia negotiate(SdpSession remote, String localIp, int localRtpPort, int localRtcpPort,
                                         boolean hasAmrWb, boolean hasAmrNb, boolean qosReady) {
            if (remote == null || remote.audioPort <= 0 || remote.connectionIp.isEmpty()) return null;
            List<String> priority = new ArrayList<>();
            if (hasAmrWb) priority.add("AMR-WB");
            if (hasAmrNb) priority.add("AMR");
            priority.add("PCMU");
            priority.add("PCMA");

            CodecSpec chosen = null;
            for (String target : priority) {
                for (CodecSpec c : remote.codecs) {
                    if (c.name.equalsIgnoreCase(target)) {
                        chosen = c;
                        break;
                    }
                }
                if (chosen != null) break;
            }
            if (chosen == null) return null;

            CodecSpec dtmf = null;
            for (CodecSpec c : remote.codecs) {
                if (c.name.equalsIgnoreCase("telephone-event") && c.clockRate == chosen.clockRate) {
                    dtmf = c;
                    break;
                }
            }
            if (dtmf == null) {
                for (CodecSpec c : remote.codecs) {
                    if (c.name.equalsIgnoreCase("telephone-event")) {
                        dtmf = c;
                        break;
                    }
                }
            }

            String answerDir = "sendrecv";
            if ("sendonly".equals(remote.direction)) answerDir = "recvonly";
            else if ("recvonly".equals(remote.direction)) answerDir = "sendonly";
            else if ("inactive".equals(remote.direction)) answerDir = "inactive";

            String family = localIp.indexOf(':') >= 0 ? "IP6" : "IP4";
            String proto = remote.proto.isEmpty() ? "RTP/AVP" : remote.proto;
            StringBuilder m = new StringBuilder("m=audio ").append(localRtpPort).append(' ').append(proto)
                .append(' ').append(chosen.pt);
            if (dtmf != null) m.append(' ').append(dtmf.pt);
            m.append("\r\n");

            StringBuilder a = new StringBuilder();
            a.append("a=rtcp:").append(localRtcpPort).append("\r\n");
            a.append("a=rtpmap:").append(chosen.pt).append(' ').append(chosen.name).append('/').append(chosen.clockRate).append("\r\n");
            if (!chosen.fmtp.isEmpty()) {
                a.append("a=fmtp:").append(chosen.pt).append(' ').append(chosen.fmtp).append("\r\n");
            }
            if (dtmf != null) {
                a.append("a=rtpmap:").append(dtmf.pt).append(" telephone-event/").append(dtmf.clockRate).append("\r\n");
                a.append("a=fmtp:").append(dtmf.pt).append(" 0-15\r\n");
            }
            if (remote.hasPrecondition) {
                a.append("a=curr:qos local ").append(qosReady ? "sendrecv" : "none").append("\r\n");
                a.append("a=curr:qos remote ").append(qosReady ? "sendrecv" : "none").append("\r\n");
                a.append("a=des:qos mandatory local sendrecv\r\n");
                a.append("a=des:qos optional remote sendrecv\r\n");
            }
            a.append("a=ptime:20\r\n");
            a.append("a=").append(answerDir).append("\r\n");

            String sid = String.valueOf(Math.abs(System.nanoTime() / 1000L));
            String sdp = "v=0\r\n" +
                "o=- " + sid + " " + sid + " IN " + family + " " + localIp + "\r\n" +
                "s=ZTE-U30Air-WFC\r\n" +
                "c=IN " + family + " " + localIp + "\r\n" +
                "t=0 0\r\n" +
                m + a;
            return new NegotiatedMedia(chosen, dtmf, remote.connectionIp, remote.audioPort,
                remote.rtcpPort, answerDir, sdp.getBytes(StandardCharsets.US_ASCII));
        }
    }

    private WfcSip() { }
}
