package dev.zte.u30air;

import android.media.MediaCodec;
import android.media.MediaFormat;
import android.net.LocalSocket;
import android.net.LocalSocketAddress;
import java.io.BufferedInputStream;
import java.io.DataInputStream;
import java.io.EOFException;
import java.io.IOException;
import java.io.OutputStream;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.security.SecureRandom;
import java.util.ArrayDeque;
import java.util.Arrays;
import java.util.Locale;
import java.util.concurrent.ConcurrentLinkedQueue;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

final class WfcMedia implements AutoCloseable {
    static final int FRAME_SAMPLES_16K = 320; // 20 ms @ 16 kHz
    static final int FRAME_BYTES_16K = FRAME_SAMPLES_16K * 2;
    private static final byte IPC_UPLINK_PCM = 0x01;
    private static final byte IPC_DOWNLINK_PCM = 0x02;
    private static final byte IPC_DTMF = 0x03;

    static final class CodecCapabilities {
        final boolean amrWb;
        final boolean amrNb;

        CodecCapabilities(boolean amrWb, boolean amrNb) {
            this.amrWb = amrWb;
            this.amrNb = amrNb;
        }

        String summary() {
            StringBuilder sb = new StringBuilder();
            if (amrWb) sb.append("AMR-WB,");
            if (amrNb) sb.append("AMR,");
            sb.append("PCMU,PCMA");
            return sb.toString();
        }
    }

    static CodecCapabilities probeCapabilities() {
        return new CodecCapabilities(
            probeCodec("audio/amr-wb", 16000, 23850),
            probeCodec("audio/3gpp", 8000, 12200)
        );
    }

    private static boolean probeCodec(String mime, int sampleRate, int bitRate) {
        MediaCodec enc = null;
        MediaCodec dec = null;
        try {
            enc = MediaCodec.createEncoderByType(mime);
            MediaFormat ef = MediaFormat.createAudioFormat(mime, sampleRate, 1);
            ef.setInteger(MediaFormat.KEY_BIT_RATE, bitRate);
            enc.configure(ef, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE);
            enc.start();

            dec = MediaCodec.createDecoderByType(mime);
            MediaFormat df = MediaFormat.createAudioFormat(mime, sampleRate, 1);
            dec.configure(df, null, null, 0);
            dec.start();
            return true;
        } catch (Throwable ignored) {
            return false;
        } finally {
            releaseCodec(enc);
            releaseCodec(dec);
        }
    }

    private static void releaseCodec(MediaCodec codec) {
        if (codec == null) return;
        try { codec.stop(); } catch (Throwable ignored) { }
        try { codec.release(); } catch (Throwable ignored) { }
    }

    final InetAddress localAddr;
    final DatagramSocket rtpSocket;
    final DatagramSocket rtcpSocket;
    final int rtpPort;
    final int rtcpPort;
    final CodecCapabilities capabilities;
    private final String audioSockPath;

    private volatile boolean started = false;
    private volatile boolean closed = false;
    private volatile WfcSip.SdpSession.NegotiatedMedia activeMedia;

    private final Object ipcLock = new Object();
    private LocalSocket ipcSocket;
    private OutputStream ipcOut;
    private final ArrayDeque<byte[]> uplinkQueue = new ArrayDeque<>();
    private final ConcurrentLinkedQueue<Character> dtmfQueue = new ConcurrentLinkedQueue<>();

    private Thread ipcThread;
    private Thread senderThread;
    private Thread receiverThread;
    private Thread rtcpThread;

    WfcMedia(InetAddress localAddr, String audioSockPath, CodecCapabilities capabilities) throws IOException {
        this.localAddr = localAddr;
        this.audioSockPath = audioSockPath == null ? "" : audioSockPath;
        this.capabilities = capabilities == null ? new CodecCapabilities(false, false) : capabilities;

        DatagramSocket rtp = null;
        DatagramSocket rtcp = null;
        for (int attempt = 0; attempt < 16; attempt++) {
            DatagramSocket candidate = new DatagramSocket(new InetSocketAddress(localAddr, 0));
            int port = candidate.getLocalPort();
            if (port % 2 == 0) {
                try {
                    rtcp = new DatagramSocket(new InetSocketAddress(localAddr, port + 1));
                    rtp = candidate;
                    break;
                } catch (IOException ignored) {
                    candidate.close();
                }
            } else {
                candidate.close();
            }
        }
        if (rtp == null) {
            rtp = new DatagramSocket(new InetSocketAddress(localAddr, 0));
            rtcp = new DatagramSocket(new InetSocketAddress(localAddr, 0));
        }
        this.rtpSocket = rtp;
        this.rtcpSocket = rtcp;
        this.rtpPort = rtp.getLocalPort();
        this.rtcpPort = rtcp.getLocalPort();
    }

    synchronized void configure(WfcSip.SdpSession.NegotiatedMedia media) {
        if (closed || media == null) return;
        this.activeMedia = media;
        if (started) return;
        started = true;

        if (!audioSockPath.isEmpty()) {
            ipcThread = new Thread(this::runIpcLoop, "zte-wfc-audio-ipc");
            ipcThread.setDaemon(true);
            ipcThread.start();
        }
        senderThread = new Thread(this::runSenderLoop, "zte-wfc-rtp-tx");
        senderThread.setDaemon(true);
        senderThread.start();

        receiverThread = new Thread(this::runReceiverLoop, "zte-wfc-rtp-rx");
        receiverThread.setDaemon(true);
        receiverThread.start();

        rtcpThread = new Thread(this::runRtcpLoop, "zte-wfc-rtcp-rx");
        rtcpThread.setDaemon(true);
        rtcpThread.start();
    }

    void sendDtmf(char digit) {
        char upper = Character.toUpperCase(digit);
        if ((upper >= '0' && upper <= '9') || upper == '*' || upper == '#' || (upper >= 'A' && upper <= 'D')) {
            dtmfQueue.add(upper);
        }
    }

    private void runIpcLoop() {
        while (!closed) {
            LocalSocket sock = null;
            try {
                sock = new LocalSocket();
                sock.connect(new LocalSocketAddress(audioSockPath, LocalSocketAddress.Namespace.FILESYSTEM));
                synchronized (ipcLock) {
                    if (closed) {
                        sock.close();
                        return;
                    }
                    ipcSocket = sock;
                    ipcOut = sock.getOutputStream();
                }
                DataInputStream in = new DataInputStream(new BufferedInputStream(sock.getInputStream()));
                while (!closed) {
                    int kind = in.readUnsignedByte();
                    int len = in.readUnsignedShort();
                    if (len > 4096) throw new IOException("oversized audio frame");
                    byte[] data = new byte[len];
                    in.readFully(data);
                    if (kind == IPC_UPLINK_PCM && len == FRAME_BYTES_16K) {
                        synchronized (uplinkQueue) {
                            while (uplinkQueue.size() >= 8) {
                                uplinkQueue.pollFirst();
                            }
                            uplinkQueue.addLast(data);
                        }
                    } else if (kind == IPC_DTMF && len >= 1) {
                        sendDtmf((char) (data[0] & 0xff));
                    }
                }
            } catch (EOFException eof) {
                // Reconnect cleanly while call remains active.
            } catch (Throwable ignored) {
            } finally {
                synchronized (ipcLock) {
                    if (ipcSocket == sock) {
                        ipcSocket = null;
                        ipcOut = null;
                    }
                }
                if (sock != null) {
                    try { sock.close(); } catch (IOException ignored) { }
                }
            }
            if (!closed) {
                try { Thread.sleep(250); } catch (InterruptedException ignored) { break; }
            }
        }
    }

    private void sendDownlinkPcm(byte[] pcm16Le) {
        if (pcm16Le == null || pcm16Le.length != FRAME_BYTES_16K) return;
        OutputStream out;
        synchronized (ipcLock) {
            out = ipcOut;
        }
        if (out == null) return;
        byte[] frame = new byte[3 + pcm16Le.length];
        frame[0] = IPC_DOWNLINK_PCM;
        frame[1] = (byte) ((pcm16Le.length >> 8) & 0xff);
        frame[2] = (byte) (pcm16Le.length & 0xff);
        System.arraycopy(pcm16Le, 0, frame, 3, pcm16Le.length);
        try {
            synchronized (ipcLock) {
                if (ipcOut == out) {
                    out.write(frame);
                }
            }
        } catch (IOException ignored) {
            synchronized (ipcLock) {
                if (ipcOut == out) {
                    ipcOut = null;
                }
            }
        }
    }

    private void runSenderLoop() {
        SecureRandom rng = new SecureRandom();
        int seq = rng.nextInt(0xffff);
        long ssrc = rng.nextInt() & 0xffffffffL;
        long timestamp = rng.nextInt() & 0xffffffffL;
        long nextTick = System.nanoTime();
        long frameCounter = 0;

        String encoderCodecName = "";
        int encoderBitrate = 0;
        MediaCodec encoder = null;
        long encPtsUs = 0;

        int activeDtmfCode = -1;
        int dtmfStep = 0;
        long dtmfStartTs = 0;

        try {
            while (!closed) {
                nextTick += 20_000_000L;
                long now = System.nanoTime();
                long waitNs = nextTick - now;
                if (waitNs > 1_000_000L) {
                    try {
                        Thread.sleep(waitNs / 1_000_000L, (int) (waitNs % 1_000_000L));
                    } catch (InterruptedException ignored) {
                        break;
                    }
                } else if (waitNs < -100_000_000L) {
                    nextTick = now;
                }

                WfcSip.SdpSession.NegotiatedMedia media = activeMedia;
                if (media == null || "inactive".equals(media.direction) || "recvonly".equals(media.direction)) {
                    continue;
                }
                InetAddress remoteAddr;
                try {
                    remoteAddr = InetAddress.getByName(media.remoteIp);
                } catch (IOException ignored) {
                    continue;
                }

                int clock = media.codec.clockRate;
                int tsStep = (clock == 16000) ? 320 : 160;
                boolean canDtmf = media.dtmf != null;

                if (activeDtmfCode < 0 && canDtmf && !dtmfQueue.isEmpty()) {
                    Character ch = dtmfQueue.poll();
                    if (ch != null) {
                        int code = dtmfEventCode(ch);
                        if (code >= 0) {
                            activeDtmfCode = code;
                            dtmfStep = 0;
                            dtmfStartTs = timestamp;
                        }
                    }
                }

                if (activeDtmfCode >= 0 && canDtmf) {
                    // RFC 4733: 1 start (M=1), 4 continuation (~100ms), 3 end (E=1).
                    boolean start = dtmfStep == 0;
                    boolean end = dtmfStep >= 5;
                    int duration = Math.min(dtmfStep + 1, 5) * tsStep;
                    byte[] payload = new byte[4];
                    payload[0] = (byte) activeDtmfCode;
                    payload[1] = (byte) ((end ? 0x80 : 0x00) | 10);
                    payload[2] = (byte) ((duration >> 8) & 0xff);
                    payload[3] = (byte) (duration & 0xff);
                    sendRtpPacket(remoteAddr, media.remoteRtpPort, media.dtmf.pt, start, seq++, dtmfStartTs, ssrc, payload);
                    dtmfStep++;
                    if (dtmfStep >= 8) {
                        activeDtmfCode = -1;
                        timestamp += 5L * tsStep;
                    }
                    continue;
                }

                byte[] pcmBytes;
                synchronized (uplinkQueue) {
                    pcmBytes = uplinkQueue.pollFirst();
                }
                short[] pcm16 = pcmBytes != null ? bytesToShorts(pcmBytes) : new short[FRAME_SAMPLES_16K];

                String codecName = media.codec.name;
                int targetBitrate = chooseBitrate(codecName, media.codec.fmtp);
                if (!codecName.equals(encoderCodecName) || encoderBitrate != targetBitrate) {
                    releaseCodec(encoder);
                    encoder = null;
                    encoderCodecName = codecName;
                    encoderBitrate = targetBitrate;
                    if ("AMR-WB".equalsIgnoreCase(codecName)) {
                        encoder = openCodec("audio/amr-wb", 16000, targetBitrate, true);
                    } else if ("AMR".equalsIgnoreCase(codecName)) {
                        encoder = openCodec("audio/3gpp", 8000, targetBitrate, true);
                    }
                }

                byte[] payload = null;
                if ("AMR-WB".equalsIgnoreCase(codecName) && encoder != null) {
                    byte[] storage = transcodeCodec(encoder, shortsToBytes(pcm16), encPtsUs);
                    encPtsUs += 20_000L;
                    payload = WfcCodec.packRfc4867(storage, true, media.codec.octetAligned);
                } else if ("AMR".equalsIgnoreCase(codecName) && encoder != null) {
                    short[] pcm8 = WfcCodec.downsample16to8(pcm16);
                    byte[] storage = transcodeCodec(encoder, shortsToBytes(pcm8), encPtsUs);
                    encPtsUs += 20_000L;
                    payload = WfcCodec.packRfc4867(storage, false, media.codec.octetAligned);
                } else if ("PCMA".equalsIgnoreCase(codecName)) {
                    payload = WfcCodec.encodeG711(WfcCodec.downsample16to8(pcm16), true);
                } else if ("PCMU".equalsIgnoreCase(codecName)) {
                    payload = WfcCodec.encodeG711(WfcCodec.downsample16to8(pcm16), false);
                }

                if (payload != null && payload.length > 0) {
                    sendRtpPacket(remoteAddr, media.remoteRtpPort, media.codec.pt, frameCounter == 0,
                        seq++, timestamp, ssrc, payload);
                    timestamp += tsStep;
                    frameCounter++;
                    if (frameCounter % 250 == 0) {
                        sendRtcpRr(remoteAddr, media.remoteRtcpPort, ssrc);
                    }
                }
            }
        } finally {
            releaseCodec(encoder);
        }
    }

    private void runReceiverLoop() {
        byte[] packetBuf = new byte[2048];
        String decoderCodecName = "";
        MediaCodec decoder = null;
        long decPtsUs = 0;

        try {
            while (!closed) {
                DatagramPacket pkt = new DatagramPacket(packetBuf, packetBuf.length);
                try {
                    rtpSocket.receive(pkt);
                } catch (IOException err) {
                    if (closed) break;
                    continue;
                }
                int len = pkt.getLength();
                if (len < 12) continue;
                int v = (packetBuf[0] >> 6) & 3;
                if (v != 2) continue;
                boolean pad = (packetBuf[0] & 0x20) != 0;
                boolean ext = (packetBuf[0] & 0x10) != 0;
                int cc = packetBuf[0] & 0x0f;
                int pt = packetBuf[1] & 0x7f;
                int off = 12 + cc * 4;
                if (ext) {
                    if (off + 4 > len) continue;
                    int extWords = ((packetBuf[off + 2] & 0xff) << 8) | (packetBuf[off + 3] & 0xff);
                    off += 4 + extWords * 4;
                }
                int end = len;
                if (pad && end > off) {
                    int padLen = packetBuf[end - 1] & 0xff;
                    if (padLen <= end - off) end -= padLen;
                }
                if (off >= end) continue;

                WfcSip.SdpSession.NegotiatedMedia media = activeMedia;
                if (media == null) continue;
                if (media.dtmf != null && pt == media.dtmf.pt) continue;
                if (pt != media.codec.pt) continue;

                String codecName = media.codec.name;
                if (!codecName.equals(decoderCodecName)) {
                    releaseCodec(decoder);
                    decoder = null;
                    decoderCodecName = codecName;
                    if ("AMR-WB".equalsIgnoreCase(codecName)) {
                        decoder = openCodec("audio/amr-wb", 16000, 0, false);
                    } else if ("AMR".equalsIgnoreCase(codecName)) {
                        decoder = openCodec("audio/3gpp", 8000, 0, false);
                    }
                }

                int payloadLen = end - off;
                if ("AMR-WB".equalsIgnoreCase(codecName) && decoder != null) {
                    byte[][] frames = WfcCodec.unpackRfc4867(packetBuf, off, payloadLen, true, media.codec.octetAligned);
                    for (byte[] frame : frames) {
                        byte[] pcm16 = transcodeCodec(decoder, frame, decPtsUs);
                        decPtsUs += 20_000L;
                        if (pcm16 != null && pcm16.length == FRAME_BYTES_16K) {
                            sendDownlinkPcm(pcm16);
                        }
                    }
                } else if ("AMR".equalsIgnoreCase(codecName) && decoder != null) {
                    byte[][] frames = WfcCodec.unpackRfc4867(packetBuf, off, payloadLen, false, media.codec.octetAligned);
                    for (byte[] frame : frames) {
                        byte[] pcm8Bytes = transcodeCodec(decoder, frame, decPtsUs);
                        decPtsUs += 20_000L;
                        if (pcm8Bytes != null && pcm8Bytes.length == 320) {
                            short[] pcm16 = WfcCodec.upsample8to16(bytesToShorts(pcm8Bytes));
                            sendDownlinkPcm(shortsToBytes(pcm16));
                        }
                    }
                } else if ("PCMA".equalsIgnoreCase(codecName) || "PCMU".equalsIgnoreCase(codecName)) {
                    boolean alaw = "PCMA".equalsIgnoreCase(codecName);
                    short[] pcm8 = WfcCodec.decodeG711(packetBuf, off, payloadLen, alaw);
                    short[] pcm16 = WfcCodec.upsample8to16(pcm8);
                    byte[] pcmBytes = shortsToBytes(pcm16);
                    for (int pos = 0; pos + FRAME_BYTES_16K <= pcmBytes.length; pos += FRAME_BYTES_16K) {
                        sendDownlinkPcm(Arrays.copyOfRange(pcmBytes, pos, pos + FRAME_BYTES_16K));
                    }
                }
            }
        } finally {
            releaseCodec(decoder);
        }
    }

    private void runRtcpLoop() {
        byte[] buf = new byte[1024];
        while (!closed) {
            try {
                rtcpSocket.receive(new DatagramPacket(buf, buf.length));
            } catch (IOException err) {
                if (closed) break;
            }
        }
    }

    private void sendRtpPacket(InetAddress addr, int port, int pt, boolean marker, int seq,
                               long ts, long ssrc, byte[] payload) {
        byte[] rtp = new byte[12 + payload.length];
        rtp[0] = (byte) 0x80;
        rtp[1] = (byte) ((marker ? 0x80 : 0) | (pt & 0x7f));
        rtp[2] = (byte) ((seq >> 8) & 0xff);
        rtp[3] = (byte) (seq & 0xff);
        rtp[4] = (byte) ((ts >> 24) & 0xff);
        rtp[5] = (byte) ((ts >> 16) & 0xff);
        rtp[6] = (byte) ((ts >> 8) & 0xff);
        rtp[7] = (byte) (ts & 0xff);
        rtp[8] = (byte) ((ssrc >> 24) & 0xff);
        rtp[9] = (byte) ((ssrc >> 16) & 0xff);
        rtp[10] = (byte) ((ssrc >> 8) & 0xff);
        rtp[11] = (byte) (ssrc & 0xff);
        System.arraycopy(payload, 0, rtp, 12, payload.length);
        try {
            rtpSocket.send(new DatagramPacket(rtp, rtp.length, addr, port));
        } catch (IOException ignored) { }
    }

    private void sendRtcpRr(InetAddress addr, int port, long ssrc) {
        if (port <= 0) return;
        byte[] rr = new byte[8];
        rr[0] = (byte) 0x80; // V=2, RC=0
        rr[1] = (byte) 201;  // RR
        rr[3] = 1;           // length = 1 (32-bit word minus 1)
        rr[4] = (byte) ((ssrc >> 24) & 0xff);
        rr[5] = (byte) ((ssrc >> 16) & 0xff);
        rr[6] = (byte) ((ssrc >> 8) & 0xff);
        rr[7] = (byte) (ssrc & 0xff);
        try {
            rtcpSocket.send(new DatagramPacket(rr, rr.length, addr, port));
        } catch (IOException ignored) { }
    }

    private static MediaCodec openCodec(String mime, int sampleRate, int bitRate, boolean encode) {
        try {
            MediaCodec codec = encode ? MediaCodec.createEncoderByType(mime) : MediaCodec.createDecoderByType(mime);
            MediaFormat format = MediaFormat.createAudioFormat(mime, sampleRate, 1);
            if (encode && bitRate > 0) {
                format.setInteger(MediaFormat.KEY_BIT_RATE, bitRate);
            }
            codec.configure(format, null, null, encode ? MediaCodec.CONFIGURE_FLAG_ENCODE : 0);
            codec.start();
            return codec;
        } catch (Throwable ignored) {
            return null;
        }
    }

    private static byte[] transcodeCodec(MediaCodec codec, byte[] input, long ptsUs) {
        if (codec == null || input == null || input.length == 0) return null;
        try {
            int inIdx = codec.dequeueInputBuffer(10_000);
            if (inIdx < 0) return null;
            ByteBuffer inBuf = codec.getInputBuffer(inIdx);
            if (inBuf == null) return null;
            inBuf.clear();
            inBuf.put(input);
            codec.queueInputBuffer(inIdx, 0, input.length, ptsUs, 0);

            MediaCodec.BufferInfo info = new MediaCodec.BufferInfo();
            for (int attempt = 0; attempt < 4; attempt++) {
                int outIdx = codec.dequeueOutputBuffer(info, attempt == 0 ? 10_000 : 1_000);
                if (outIdx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED || outIdx == MediaCodec.INFO_TRY_AGAIN_LATER) {
                    if (outIdx == MediaCodec.INFO_TRY_AGAIN_LATER) break;
                    continue;
                }
                if (outIdx < 0) break;
                ByteBuffer outBuf = codec.getOutputBuffer(outIdx);
                byte[] out = null;
                if (outBuf != null && info.size > 0 && (info.flags & MediaCodec.BUFFER_FLAG_CODEC_CONFIG) == 0) {
                    outBuf.position(info.offset);
                    outBuf.limit(info.offset + info.size);
                    out = new byte[info.size];
                    outBuf.get(out);
                }
                codec.releaseOutputBuffer(outIdx, false);
                if (out != null) return out;
            }
        } catch (Throwable ignored) { }
        return null;
    }

    private static int chooseBitrate(String codecName, String fmtp) {
        boolean wb = "AMR-WB".equalsIgnoreCase(codecName);
        boolean nb = "AMR".equalsIgnoreCase(codecName);
        if (!wb && !nb) return 0;
        int[] rates = wb ? WfcCodec.AMR_WB_RATES : WfcCodec.AMR_NB_RATES;
        int maxIdx = rates.length - 1;
        if (fmtp != null && !fmtp.isEmpty()) {
            Matcher m = Pattern.compile("mode-set=([0-9,]+)", Pattern.CASE_INSENSITIVE).matcher(fmtp);
            if (m.find()) {
                int best = -1;
                for (String token : m.group(1).split(",")) {
                    try {
                        int idx = Integer.parseInt(token.trim());
                        if (idx >= 0 && idx < rates.length && idx > best) best = idx;
                    } catch (NumberFormatException ignored) { }
                }
                if (best >= 0) maxIdx = best;
            }
        }
        return rates[maxIdx];
    }

    private static int dtmfEventCode(char c) {
        if (c >= '0' && c <= '9') return c - '0';
        if (c == '*') return 10;
        if (c == '#') return 11;
        if (c >= 'A' && c <= 'D') return 12 + (c - 'A');
        return -1;
    }

    private static short[] bytesToShorts(byte[] bytes) {
        short[] out = new short[bytes.length / 2];
        ByteBuffer.wrap(bytes).order(ByteOrder.LITTLE_ENDIAN).asShortBuffer().get(out);
        return out;
    }

    private static byte[] shortsToBytes(short[] shorts) {
        byte[] out = new byte[shorts.length * 2];
        ByteBuffer.wrap(out).order(ByteOrder.LITTLE_ENDIAN).asShortBuffer().put(shorts);
        return out;
    }

    @Override
    public void close() {
        closed = true;
        synchronized (ipcLock) {
            if (ipcSocket != null) {
                try { ipcSocket.close(); } catch (IOException ignored) { }
                ipcSocket = null;
                ipcOut = null;
            }
        }
        try { rtpSocket.close(); } catch (Exception ignored) { }
        try { rtcpSocket.close(); } catch (Exception ignored) { }
        for (Thread t : new Thread[]{ipcThread, senderThread, receiverThread, rtcpThread}) {
            if (t != null) {
                t.interrupt();
                try { t.join(300); } catch (InterruptedException ignored) { }
            }
        }
    }
}
