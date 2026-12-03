package dev.zte.u30air;

import java.util.Arrays;

final class WfcCodec {
    // 3GPP TS 26.101 / RFC 4867 AMR-NB core speech bit counts by Frame Type (0..8, 15=NO_DATA).
    static final int[] AMR_NB_BITS = {95, 103, 118, 134, 148, 159, 204, 244, 39, -1, -1, -1, -1, -1, -1, 0};
    // 3GPP TS 26.201 / RFC 4867 AMR-WB core speech bit counts by Frame Type (0..9, 15=NO_DATA).
    static final int[] AMR_WB_BITS = {132, 177, 253, 285, 317, 365, 397, 461, 477, 40, -1, -1, -1, -1, -1, 0};

    static final int[] AMR_NB_RATES = {4750, 5150, 5900, 6700, 7400, 7950, 10200, 12200};
    static final int[] AMR_WB_RATES = {6600, 8850, 12650, 14250, 15850, 18250, 19850, 23050, 23850};

    static byte[] encodeG711(short[] pcm, boolean alaw) {
        byte[] out = new byte[pcm.length];
        for (int i = 0; i < pcm.length; i++) {
            out[i] = alaw ? linearToAlaw(pcm[i]) : linearToUlaw(pcm[i]);
        }
        return out;
    }

    static short[] decodeG711(byte[] data, int off, int len, boolean alaw) {
        short[] out = new short[len];
        for (int i = 0; i < len; i++) {
            out[i] = alaw ? alawToLinear(data[off + i]) : ulawToLinear(data[off + i]);
        }
        return out;
    }

    private static byte linearToUlaw(int sample) {
        final int bias = 0x84;
        final int clip = 32635;
        int sign = (sample >> 8) & 0x80;
        if (sign != 0) sample = -sample;
        if (sample > clip) sample = clip;
        sample += bias;
        int exponent = 7;
        for (int expMask = 0x4000; (sample & expMask) == 0 && exponent > 0; exponent--, expMask >>= 1) { }
        int mantissa = (sample >> (exponent + 3)) & 0x0f;
        return (byte) ~(sign | (exponent << 4) | mantissa);
    }

    private static short ulawToLinear(byte ulawByte) {
        int ulaw = ~ulawByte & 0xff;
        int sign = ulaw & 0x80;
        int exponent = (ulaw >> 4) & 0x07;
        int mantissa = ulaw & 0x0f;
        int sample = ((mantissa << 3) + 0x84) << exponent;
        sample -= 0x84;
        return (short) (sign != 0 ? -sample : sample);
    }

    private static byte linearToAlaw(int sample) {
        int sign = (sample < 0) ? 0x00 : 0x80;
        if (sample < 0) {
            sample = (sample == Short.MIN_VALUE) ? 32767 : -sample;
        }
        if (sample > 32767) sample = 32767;
        int exponent = 0;
        int mantissa;
        if (sample >= 256) {
            exponent = 7;
            for (int expMask = 0x4000; (sample & expMask) == 0 && exponent > 1; exponent--, expMask >>= 1) { }
            mantissa = (sample >> (exponent + 3)) & 0x0f;
        } else {
            mantissa = sample >> 4;
        }
        return (byte) ((sign | (exponent << 4) | mantissa) ^ 0x55);
    }

    private static short alawToLinear(byte alawByte) {
        int a = (alawByte & 0xff) ^ 0x55;
        int sign = a & 0x80;
        int exponent = (a >> 4) & 0x07;
        int mantissa = a & 0x0f;
        int sample = (exponent == 0) ? ((mantissa << 4) + 8) : (((mantissa << 4) + 0x108) << (exponent - 1));
        return (short) (sign != 0 ? sample : -sample);
    }

    static short[] downsample16to8(short[] in16) {
        short[] out8 = new short[in16.length / 2];
        for (int i = 0; i < out8.length; i++) {
            out8[i] = (short) ((in16[2 * i] + in16[2 * i + 1]) >> 1);
        }
        return out8;
    }

    static short[] upsample8to16(short[] in8) {
        short[] out16 = new short[in8.length * 2];
        for (int i = 0; i < in8.length; i++) {
            short cur = in8[i];
            short next = (i + 1 < in8.length) ? in8[i + 1] : cur;
            out16[2 * i] = cur;
            out16[2 * i + 1] = (short) ((cur + next) >> 1);
        }
        return out16;
    }

    // Converts a 3GPP storage frame ([0|FT(4)|Q(1)|00] + speech) to an RFC 4867 RTP payload.
    static byte[] packRfc4867(byte[] storageFrame, boolean wideband, boolean octetAligned) {
        if (storageFrame == null || storageFrame.length < 1) return null;
        int toc = storageFrame[0] & 0xff;
        int ft = (toc >> 3) & 0x0f;
        int q = (toc >> 2) & 0x01;
        int[] table = wideband ? AMR_WB_BITS : AMR_NB_BITS;
        int bits = table[ft];
        if (bits < 0) return null;
        int dataBytes = (bits + 7) / 8;
        if (storageFrame.length < 1 + dataBytes) return null;

        if (octetAligned) {
            byte[] rtp = new byte[2 + dataBytes];
            rtp[0] = (byte) 0xf0; // CMR = 15 (no mode request)
            rtp[1] = (byte) ((ft << 3) | (q << 2)); // F=0
            System.arraycopy(storageFrame, 1, rtp, 2, dataBytes);
            return rtp;
        }
        // Bandwidth-efficient: 4-bit CMR (1111) + 6-bit ToC (F=0, FT, Q) + core bits.
        int totalBits = 10 + bits;
        byte[] rtp = new byte[(totalBits + 7) / 8];
        int bitPos = 0;
        writeBits(rtp, bitPos, 0x0f, 4); bitPos += 4;
        writeBits(rtp, bitPos, (ft << 1) | q, 6); bitPos += 6;
        for (int i = 0; i < bits; i++) {
            int srcByte = 1 + (i >> 3);
            int srcBit = 7 - (i & 7);
            int bit = (storageFrame[srcByte] >> srcBit) & 1;
            if (bit != 0) {
                rtp[bitPos >> 3] |= (byte) (1 << (7 - (bitPos & 7)));
            }
            bitPos++;
        }
        return rtp;
    }

    // Converts an RFC 4867 RTP payload (single or multi-frame, returns first speech frame) to 3GPP storage frames.
    static byte[][] unpackRfc4867(byte[] rtp, int off, int len, boolean wideband, boolean octetAligned) {
        if (len < 2) return new byte[0][];
        int[] table = wideband ? AMR_WB_BITS : AMR_NB_BITS;
        if (octetAligned) {
            int pos = off + 1; // skip CMR byte
            int end = off + len;
            java.util.List<Integer> fts = new java.util.ArrayList<>();
            java.util.List<Integer> qs = new java.util.ArrayList<>();
            while (pos < end) {
                int toc = rtp[pos++] & 0xff;
                fts.add((toc >> 3) & 0x0f);
                qs.add((toc >> 2) & 0x01);
                if ((toc & 0x80) == 0) break;
            }
            byte[][] frames = new byte[fts.size()][];
            int count = 0;
            for (int i = 0; i < fts.size(); i++) {
                int ft = fts.get(i);
                int q = qs.get(i);
                int bits = table[ft];
                if (bits < 0) break;
                int bytes = (bits + 7) / 8;
                if (pos + bytes > end) break;
                byte[] frame = new byte[1 + bytes];
                frame[0] = (byte) ((ft << 3) | (q << 2));
                System.arraycopy(rtp, pos, frame, 1, bytes);
                pos += bytes;
                if (bits > 0) frames[count++] = frame;
            }
            return Arrays.copyOf(frames, count);
        }

        // Bandwidth-efficient: 4-bit CMR + repeated 6-bit ToCs + packed speech bits.
        int totalBits = len * 8;
        int bitPos = 4; // skip 4-bit CMR
        java.util.List<Integer> fts = new java.util.ArrayList<>();
        java.util.List<Integer> qs = new java.util.ArrayList<>();
        while (bitPos + 6 <= totalBits) {
            int toc = readBits(rtp, off, bitPos, 6);
            bitPos += 6;
            int f = (toc >> 5) & 1;
            int ft = (toc >> 1) & 0x0f;
            int q = toc & 1;
            fts.add(ft);
            qs.add(q);
            if (f == 0) break;
        }
        byte[][] frames = new byte[fts.size()][];
        int count = 0;
        for (int i = 0; i < fts.size(); i++) {
            int ft = fts.get(i);
            int q = qs.get(i);
            int bits = table[ft];
            if (bits < 0 || bitPos + bits > totalBits) break;
            int bytes = (bits + 7) / 8;
            byte[] frame = new byte[1 + bytes];
            frame[0] = (byte) ((ft << 3) | (q << 2));
            for (int b = 0; b < bits; b++) {
                int bit = readBit(rtp, off, bitPos++);
                if (bit != 0) {
                    frame[1 + (b >> 3)] |= (byte) (1 << (7 - (b & 7)));
                }
            }
            if (bits > 0) frames[count++] = frame;
        }
        return Arrays.copyOf(frames, count);
    }

    private static void writeBits(byte[] dst, int bitPos, int value, int count) {
        for (int i = count - 1; i >= 0; i--) {
            if (((value >> i) & 1) != 0) {
                dst[bitPos >> 3] |= (byte) (1 << (7 - (bitPos & 7)));
            }
            bitPos++;
        }
    }

    private static int readBits(byte[] src, int baseOff, int bitPos, int count) {
        int val = 0;
        for (int i = 0; i < count; i++) {
            val = (val << 1) | readBit(src, baseOff, bitPos + i);
        }
        return val;
    }

    private static int readBit(byte[] src, int baseOff, int bitPos) {
        return (src[baseOff + (bitPos >> 3)] >> (7 - (bitPos & 7))) & 1;
    }

    private WfcCodec() { }
}
