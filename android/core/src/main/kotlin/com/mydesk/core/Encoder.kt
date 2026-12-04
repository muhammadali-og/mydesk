package com.mydesk.core

import java.nio.Buffer
import java.nio.ByteBuffer
import java.nio.ByteOrder

class Rect(val x: Int, val y: Int, val w: Int, val h: Int) {
    override fun equals(other: Any?) = other is Rect && x == other.x && y == other.y && w == other.w && h == other.h
    override fun hashCode() = ((x * 31 + y) * 31 + w) * 31 + h
    override fun toString() = "Rect($x,$y,$w,$h)"
}

/** Result of a diff: rects to send and whether the frame is a keyframe. */
class DiffResult(val rects: List<Rect>, val key: Boolean)

/**
 * The MyDesk "codec": 64 px tile diff, row-run merge, keyframe when >45 % of tiles changed (or forced),
 * keyframes split into 128-row bands. Frames are packed 4-byte-pixel arrays (w*h*4). Port of host/encoder.go.
 */
class TileEncoder(val w: Int, val h: Int) {
    private var prev: ByteArray? = null

    fun diff(cur: ByteArray, force: Boolean): DiffResult {
        if (cur.size != w * h * 4) return DiffResult(emptyList(), false)
        val p = prev
        if (p == null || force) {
            prev = cur.copyOf()
            return DiffResult(bands(w, h), true)
        }
        val cols = (w + TILE - 1) / TILE
        val rows = (h + TILE - 1) / TILE
        val changed = BooleanArray(cols * rows)
        var n = 0
        val stride = w * 4
        val cb = ByteBuffer.wrap(cur)
        val pb = ByteBuffer.wrap(p)
        for (ty in 0 until rows) {
            val y0 = ty * TILE
            val y1 = minOf((ty + 1) * TILE, h)
            for (tx in 0 until cols) {
                val x0 = tx * TILE * 4
                val x1 = minOf((tx + 1) * TILE, w) * 4
                for (y in y0 until y1) {
                    val off = y * stride
                    (cb as Buffer).clear(); (cb as Buffer).limit(off + x1); (cb as Buffer).position(off + x0)
                    (pb as Buffer).clear(); (pb as Buffer).limit(off + x1); (pb as Buffer).position(off + x0)
                    if (cb != pb) {
                        changed[ty * cols + tx] = true
                        n++
                        break
                    }
                }
            }
        }
        if (n == 0) return DiffResult(emptyList(), false)
        System.arraycopy(cur, 0, p, 0, cur.size)
        if (n > KEYFRAME_THRESHOLD * cols * rows) return DiffResult(bands(w, h), true)
        return DiffResult(mergeTiles(changed, cols, rows, w, h), false)
    }

    companion object {
        const val TILE = 64
        const val KEYFRAME_THRESHOLD = 0.45
        const val MAX_MERGED_HEIGHT = 256
        const val KEY_BAND_HEIGHT = 128
        const val FRAME_TYPE_IMAGE = 1
        const val FRAME_HEADER = 12
        const val RECT_HEADER = 12

        fun bands(w: Int, h: Int): List<Rect> {
            val out = ArrayList<Rect>()
            var y = 0
            while (y < h) { out.add(Rect(0, y, w, minOf(KEY_BAND_HEIGHT, h - y))); y += KEY_BAND_HEIGHT }
            return out
        }

        /** Joins horizontal runs of changed tiles, then stacks runs with identical x/width from consecutive tile rows. */
        fun mergeTiles(changed: BooleanArray, cols: Int, rows: Int, w: Int, h: Int): List<Rect> {
            val out = ArrayList<IntArray>() // x, y, w, h
            var open = HashMap<Long, Int>()
            for (ty in 0 until rows) {
                val next = HashMap<Long, Int>()
                val y = ty * TILE
                val th = minOf(TILE, h - y)
                var tx = 0
                while (tx < cols) {
                    if (!changed[ty * cols + tx]) { tx++; continue }
                    val start = tx
                    while (tx < cols && changed[ty * cols + tx]) tx++
                    val x = start * TILE
                    val rw = minOf(tx * TILE, w) - x
                    val key = (x.toLong() shl 32) or rw.toLong()
                    val i = open[key]
                    if (i != null && out[i][3] + th <= MAX_MERGED_HEIGHT) {
                        out[i][3] += th
                        next[key] = i
                    } else {
                        out.add(intArrayOf(x, y, rw, th))
                        next[key] = out.size - 1
                    }
                }
                open = next
            }
            return out.map { Rect(it[0], it[1], it[2], it[3]) }
        }

        /** Binary frame layout of docs/PROTOCOL.md (little-endian). */
        fun packFrame(seq: Long, key: Boolean, w: Int, h: Int, rects: List<Rect>, jpegs: List<ByteArray>): ByteArray {
            var size = FRAME_HEADER
            for (j in jpegs) size += RECT_HEADER + j.size
            val b = ByteBuffer.allocate(size).order(ByteOrder.LITTLE_ENDIAN)
            b.put(FRAME_TYPE_IMAGE.toByte())
            b.put((if (key) 1 else 0).toByte())
            b.putInt(seq.toInt())
            b.putShort(w.toShort())
            b.putShort(h.toShort())
            b.putShort(rects.size.toShort())
            for ((i, r) in rects.withIndex()) {
                b.putShort(r.x.toShort()); b.putShort(r.y.toShort()); b.putShort(r.w.toShort()); b.putShort(r.h.toShort())
                b.putInt(jpegs[i].size)
                b.put(jpegs[i])
            }
            return b.array()
        }

        /**
         * Copies [src] into a packed w*h*4 array, nearest-neighbour scaled to outW x outH. Bytes are copied
         * verbatim, so the channel order (RGBA/ARGB) is irrelevant here.
         */
        fun pack(src: ScreenFrame, outW: Int, outH: Int): ByteArray {
            val out = ByteArray(outW * outH * 4)
            val buf = src.buf.duplicate()
            val rowTmp = ByteArray(src.w * 4)
            val dup = (buf as Buffer)
            var lastSy = -1
            for (y in 0 until outH) {
                val sy = if (outH == src.h) y else minOf(src.h - 1, (y.toLong() * src.h / outH).toInt())
                if (sy != lastSy) {
                    val rowStart = sy * src.rowStride
                    if (src.pixelStride == 4) {
                        dup.position(rowStart)
                        buf.get(rowTmp, 0, src.w * 4)
                    } else {
                        for (x in 0 until src.w) {
                            dup.position(rowStart + x * src.pixelStride)
                            buf.get(rowTmp, x * 4, 4)
                        }
                    }
                    lastSy = sy
                }
                val o = y * outW * 4
                if (outW == src.w) {
                    System.arraycopy(rowTmp, 0, out, o, outW * 4)
                } else {
                    for (x in 0 until outW) {
                        val sx = minOf(src.w - 1, (x.toLong() * src.w / outW).toInt()) * 4
                        out[o + x * 4] = rowTmp[sx]; out[o + x * 4 + 1] = rowTmp[sx + 1]
                        out[o + x * 4 + 2] = rowTmp[sx + 2]; out[o + x * 4 + 3] = rowTmp[sx + 3]
                    }
                }
            }
            return out
        }
    }
}
