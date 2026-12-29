package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import java.io.InputStream
import java.io.OutputStream

/** File manager over the session channel (PROTOCOL_V2 B4 fs_*), a port of host/fsproto.go. */

/** A file or folder of a [FileStore]. [ref] is the store's own handle; remote text never becomes one. */
class FsNode(val name: String, val dir: Boolean, val size: Long = 0, val mtime: Long = 0, val ref: String = "")

/** The folders the owner shared. AND-app: the Storage Access Framework. Calls may throw. */
interface FileStore {
    /** The shared folders, their names unique. */
    fun roots(): List<FsNode>
    fun list(dir: FsNode): List<FsNode>
    fun read(file: FsNode): InputStream
    /** A new file in [dir]; the store may change the name, so use the returned node's. */
    fun create(dir: FsNode, name: String): Pair<FsNode, OutputStream>
    fun delete(file: FsNode)
}

/**
 * The node at "Folder/sub/file", found one component at a time among the children by display name, so nothing
 * outside the shared folders can be named. Null if there is no such node or the path is not acceptable.
 */
internal fun resolvePath(store: FileStore, path: String): FsNode? {
    val parts = path.split('/')
    if (parts.any { it.isEmpty() || it == "." || it == ".." || it.indexOf('\u0000') >= 0 }) return null
    var node = store.roots().firstOrNull { it.name == parts[0] } ?: return null
    for (p in parts.drop(1)) {
        if (!node.dir) return null
        node = store.list(node).firstOrNull { it.name == p } ?: return null
    }
    return node
}

/** Strips directories and the characters Android's storage can't hold; null if nothing usable is left. */
fun safeFileName(name: String): String? {
    val n = name.replace('\\', '/').trimEnd('/').substringAfterLast('/')
        .map { if (it < ' ' || it in "<>:\"|?*") '_' else it }.joinToString("").trim().trimEnd('.', ' ')
    if (n.isEmpty() || n == "." || n == "..") return null
    if (n.toByteArray().size <= MAX_NAME_BYTES) return n
    val ext = extension(n).takeIf { it.length <= 20 } ?: ""
    var stem = n.dropLast(ext.length)
    while ((stem + ext).toByteArray().size > MAX_NAME_BYTES) stem = stem.dropLast(if (stem.last().isLowSurrogate()) 2 else 1)
    return stem + ext
}

private const val MAX_NAME_BYTES = 200 // file systems stop at 255; leaves room for " (n)"

private fun extension(name: String) = name.lastIndexOf('.').let { if (it < 0) "" else name.substring(it) }

/** [name], or "name (n).ext" if taken; [taken] holds lower-case names (shared storage ignores case). */
fun uniqueName(name: String, taken: Set<String>): String? {
    val ext = extension(name)
    val stem = name.dropLast(ext.length)
    return (0 until 1000).map { if (it == 0) name else "$stem ($it)$ext" }.firstOrNull { it.lowercase() !in taken }
}

/** One session's transfers. Permission is the caller's check; messages arrive on one thread, cancels on any. */
internal class SessionFiles(
    private val store: FileStore,
    private val send: (JSONObject) -> Unit,
    /** Sends one inner 0x03 record; false if the session is gone. */
    private val sendChunk: (ByteArray) -> Boolean,
    private val log: (String) -> Unit,
) {
    private class Upload(val node: FsNode, val out: OutputStream, val size: Long, val path: String) {
        var written = 0L
        var chunks = 0
    }

    private class Download {
        @Volatile var cancelled = false
        val pace = FilePace()
        val lock = Object()
        fun cancel() = synchronized(lock) { cancelled = true; lock.notifyAll() }
    }

    private val uploads = HashMap<Long, Upload>() // both maps guarded by this
    private val downloads = HashMap<Long, Download>()
    private var closed = false

    private fun fail(rid: Long, error: String) = send(JSONObject().put("t", "fs_err").put("rid", rid).put("error", error))

    fun handle(t: String, m: JSONObject) {
        val rid = m.optLong("rid", -1)
        if (rid !in 0..0xffffffffL) return
        try {
            when (t) {
                "fs_list" -> list(rid, m.opt("path") as? String ?: "")
                "fs_get" -> download(rid, m.opt("path") as? String ?: "")
                "fs_ack" -> synchronized(this) { downloads[rid] }?.let { d ->
                    synchronized(d.lock) { d.pace.ack(m.optLong("n"), System.nanoTime() / 1_000_000); d.lock.notifyAll() }
                }
                "fs_put" -> upload(rid, m)
                "fs_end" -> finish(rid)
                "fs_cancel" -> synchronized(this) { drop(rid); downloads[rid]?.cancel() }
            }
        } catch (e: Exception) {
            log("files: $e")
            fail(rid, "file access failed")
        }
    }

    private fun list(rid: Long, path: String) {
        val entries = if (path == "") store.roots() else {
            val dir = resolvePath(store, path)?.takeIf { it.dir } ?: return fail(rid, "no such folder")
            store.list(dir)
        }
        val arr = JSONArray()
        entries.sortedWith(compareBy<FsNode>({ !it.dir }, { it.name.lowercase() })).forEach {
            arr.put(JSONObject().put("name", it.name).put("dir", it.dir).put("size", it.size).put("mtime", it.mtime))
        }
        send(JSONObject().put("t", "fs_list_r").put("rid", rid).put("path", path)
            .put("parent", if (path == "") JSONObject.NULL else path.substringBeforeLast('/', ""))
            .put("sep", "/").put("entries", arr))
    }

    private fun download(rid: Long, path: String) {
        val node = resolvePath(store, path)?.takeIf { !it.dir } ?: return fail(rid, "not a regular file")
        val input = store.read(node)
        val d = Download()
        synchronized(this) {
            if (closed || downloads.size >= MAX_TRANSFERS || rid in downloads) {
                input.close()
                return fail(rid, "too many transfers")
            }
            downloads[rid] = d
        }
        log("download $path")
        send(JSONObject().put("t", "fs_get_r").put("rid", rid).put("name", node.name).put("size", node.size))
        Thread({ pump(rid, input, d) }, "mydesk-download").apply { isDaemon = true }.start()
    }

    private fun pump(rid: Long, input: InputStream, d: Download) {
        try {
            input.use {
                val buf = ByteArray(4 + CHUNK)
                for (i in 0 until 4) buf[i] = (rid ushr (8 * i)).toByte()
                while (true) {
                    val size = waitWindow(d)
                    if (size == 0) {
                        if (!d.cancelled) fail(rid, "transfer stalled")
                        return
                    }
                    var n = 0
                    while (n < size) {
                        val r = input.read(buf, 4 + n, size - n)
                        if (r < 0) break
                        n += r
                    }
                    if (n > 0) {
                        synchronized(d.lock) { d.pace.send(n, System.nanoTime() / 1_000_000) }
                        if (!sendChunk(buf.copyOf(4 + n))) return
                    }
                    if (n < size) {
                        send(JSONObject().put("t", "fs_end").put("rid", rid))
                        return
                    }
                }
            }
        } catch (e: InterruptedException) {
            // session over
        } catch (e: Exception) {
            log("download: $e")
            fail(rid, "read error")
        } finally {
            synchronized(this) { if (downloads[rid] === d) downloads.remove(rid) }
        }
    }

    /** Waits until more may be sent and returns how much; 0 if cancelled or stalled. */
    private fun waitWindow(d: Download): Int = synchronized(d.lock) {
        val deadline = System.nanoTime() + ACK_TIMEOUT_MS * 1_000_000
        while (!d.cancelled && d.pace.full) {
            val left = (deadline - System.nanoTime()) / 1_000_000
            if (left <= 0) return 0
            d.lock.wait(left)
        }
        if (d.cancelled) 0 else d.pace.chunk
    }

    private fun upload(rid: Long, m: JSONObject) {
        val dirPath = m.opt("dir") as? String ?: ""
        val dir = resolvePath(store, dirPath)?.takeIf { it.dir } ?: return fail(rid, "target folder does not exist")
        val name = safeFileName(m.opt("name") as? String ?: "") ?: return fail(rid, "invalid file name")
        val size = (m.opt("size") as? Number)?.toLong() ?: -1
        if (size !in 0..MAX_UPLOAD) return fail(rid, "file too large")
        val path = synchronized(this) {
            if (closed || uploads.size >= MAX_TRANSFERS || rid in uploads) return fail(rid, "too many transfers")
            val free = uniqueName(name, store.list(dir).mapTo(HashSet()) { it.name.lowercase() }) ?: return fail(rid, "too many files with that name")
            val (node, out) = store.create(dir, free)
            val p = "$dirPath/${node.name}"
            uploads[rid] = Upload(node, out, size, p)
            p
        }
        log("upload $path")
        send(JSONObject().put("t", "fs_put_r").put("rid", rid).put("path", path))
    }

    /** One inner 0x03 record: rid (u32 LE) then data. True if it belonged to a running upload. */
    fun chunk(data: ByteArray): Boolean {
        if (data.size < 4) return false
        var rid = 0L
        for (i in 0 until 4) rid = rid or ((data[i].toLong() and 0xff) shl (8 * i))
        val len = data.size - 4
        var error: String? = null
        var chunks = 0
        synchronized(this) {
            val u = uploads[rid] ?: return false
            if (u.written + len > u.size) error = "more data than announced"
            else try {
                u.out.write(data, 4, len)
                u.written += len
                chunks = ++u.chunks
            } catch (e: Exception) {
                log("upload: $e")
                error = "write failed"
            }
            if (error != null) drop(rid)
        }
        val failed = error
        if (failed != null) fail(rid, failed)
        else send(JSONObject().put("t", "fs_ack").put("rid", rid).put("n", chunks))
        return true
    }

    private fun finish(rid: Long) {
        val u = synchronized(this) { uploads.remove(rid) } ?: return
        val closedOk = try { u.out.close(); true } catch (e: Exception) { log("upload: $e"); false }
        if (!closedOk || u.written != u.size) {
            delete(u.node)
            return fail(rid, "upload incomplete")
        }
        send(JSONObject().put("t", "fs_done").put("rid", rid).put("path", u.path).put("name", u.node.name))
    }

    /** Ends an unfinished upload and removes its partial file. Holds this. */
    private fun drop(rid: Long) {
        val u = uploads.remove(rid) ?: return
        try { u.out.close() } catch (_: Exception) {}
        delete(u.node)
    }

    private fun delete(node: FsNode) = try { store.delete(node) } catch (e: Exception) { log("could not delete ${node.name}: $e") }

    /** Stops everything; partial uploads are deleted. */
    @Synchronized fun cancelAll() {
        uploads.keys.toList().forEach { drop(it) }
        downloads.values.forEach { it.cancel() }
    }

    /** The session is over: nothing may start any more. */
    @Synchronized fun close() {
        closed = true
        cancelAll()
    }

    companion object {
        const val CHUNK = 256 shl 10
        const val MAX_TRANSFERS = 4
        const val MAX_UPLOAD = 4L shl 30
        const val ACK_TIMEOUT_MS = 60_000L
    }
}
