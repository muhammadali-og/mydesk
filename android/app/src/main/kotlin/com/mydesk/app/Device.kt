package com.mydesk.app

import android.app.ActivityManager
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.net.Uri
import android.media.MediaScannerConnection
import android.os.BatteryManager
import android.os.Build
import android.os.Environment
import android.os.StatFs
import android.provider.DocumentsContract
import android.provider.DocumentsContract.Document
import android.provider.MediaStore
import android.webkit.MimeTypeMap
import com.mydesk.core.FileStore
import com.mydesk.core.FsNode
import com.mydesk.core.safeFileName
import com.mydesk.core.uniqueName
import java.io.File
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.util.Locale
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicInteger

/** The folders the owner picked (persisted tree permissions), through the Storage Access Framework. */
class SafStore(private val ctx: Context) : FileStore {
    private val resolver get() = ctx.contentResolver
    @Volatile private var cache: List<Pair<Uri, FsNode>>? = null

    private fun trees(): List<Pair<Uri, FsNode>> = cache ?: synchronized(this) {
        val taken = HashSet<String>()
        resolver.persistedUriPermissions
            .filter { it.isReadPermission && DocumentsContract.isTreeUri(it.uri) }
            .sortedBy { it.persistedTime }
            .map { p ->
                val id = DocumentsContract.getTreeDocumentId(p.uri)
                val doc = DocumentsContract.buildDocumentUriUsingTree(p.uri, id)
                val base = (displayName(doc) ?: id.substringAfterLast(':').substringAfterLast('/'))
                    .replace('/', '_').takeUnless { it.isBlank() || it == "." || it == ".." } ?: "Folder"
                var name = base
                var n = 2
                while (!taken.add(name.lowercase())) name = "$base (${n++})"
                p.uri to FsNode(name, true, ref = doc.toString())
            }.also { cache = it }
    }

    private fun displayName(doc: Uri): String? = try {
        resolver.query(doc, arrayOf(Document.COLUMN_DISPLAY_NAME), null, null, null)?.use { if (it.moveToFirst()) it.getString(0) else null }
    } catch (_: Exception) { null }

    fun add(tree: Uri) {
        resolver.takePersistableUriPermission(tree, FLAGS)
        cache = null
    }

    fun remove(name: String): Boolean {
        val tree = trees().firstOrNull { it.second.name == name }?.first ?: return false
        try { resolver.releasePersistableUriPermission(tree, FLAGS) } finally { cache = null }
        return true
    }

    override fun roots(): List<FsNode> = trees().map { it.second }

    override fun list(dir: FsNode): List<FsNode> {
        val uri = Uri.parse(dir.ref)
        val children = DocumentsContract.buildChildDocumentsUriUsingTree(uri, DocumentsContract.getDocumentId(uri))
        val cols = arrayOf(
            Document.COLUMN_DOCUMENT_ID, Document.COLUMN_DISPLAY_NAME, Document.COLUMN_MIME_TYPE,
            Document.COLUMN_SIZE, Document.COLUMN_LAST_MODIFIED,
        )
        val out = ArrayList<FsNode>()
        val cursor = resolver.query(children, cols, null, null, null) ?: throw IOException("cannot list")
        cursor.use { c ->
            while (c.moveToNext()) {
                val id = c.getString(0) ?: continue
                val name = c.getString(1) ?: continue
                out.add(
                    FsNode(
                        name, c.getString(2) == Document.MIME_TYPE_DIR, c.getLong(3), c.getLong(4) / 1000,
                        DocumentsContract.buildDocumentUriUsingTree(uri, id).toString(),
                    ),
                )
            }
        }
        return out
    }

    override fun read(file: FsNode): InputStream = resolver.openInputStream(Uri.parse(file.ref)) ?: throw IOException("cannot open")

    override fun create(dir: FsNode, name: String): Pair<FsNode, OutputStream> {
        // octet-stream: the provider must not append an extension of its own
        val doc = DocumentsContract.createDocument(resolver, Uri.parse(dir.ref), "application/octet-stream", name)
            ?: throw IOException("cannot create")
        val node = FsNode(displayName(doc) ?: name, false, ref = doc.toString())
        return try {
            node to (resolver.openOutputStream(doc, "w") ?: throw IOException("cannot write"))
        } catch (e: Exception) {
            delete(node)
            throw e
        }
    }

    override fun delete(file: FsNode) {
        if (!DocumentsContract.deleteDocument(resolver, Uri.parse(file.ref))) throw IOException("cannot delete")
    }

    private companion object {
        const val FLAGS = Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION
    }
}

/** Files the page saves into this phone's Downloads, part by part. Before Android 10 this needs WRITE_EXTERNAL_STORAGE. */
class Downloads(private val ctx: Context) {
    private class Save(val out: OutputStream, val done: () -> Unit, val undo: () -> Unit)
    private val saves = ConcurrentHashMap<Int, Save>()
    private val ids = AtomicInteger()

    /** [name] is a file name only: folders in it are dropped, and an existing file is never replaced. */
    fun begin(name: String): Int {
        val safe = safeFileName(name) ?: throw IOException("not a file name")
        val save = if (Build.VERSION.SDK_INT >= 29) {
            val type = MimeTypeMap.getSingleton().getMimeTypeFromExtension(safe.substringAfterLast('.', "").lowercase(Locale.ROOT))
            val values = ContentValues().apply {
                put(MediaStore.MediaColumns.DISPLAY_NAME, safe)
                put(MediaStore.MediaColumns.MIME_TYPE, type ?: "application/octet-stream")
                put(MediaStore.MediaColumns.IS_PENDING, 1) // hidden from other apps until it is complete
            }
            val r = ctx.contentResolver
            val uri = r.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, values) ?: throw IOException("Downloads is not available")
            val undo: () -> Unit = { r.delete(uri, null, null) }
            val out = try { r.openOutputStream(uri) ?: throw IOException("cannot write") } catch (e: Exception) { undo(); throw e }
            Save(out, { r.update(uri, ContentValues().apply { put(MediaStore.MediaColumns.IS_PENDING, 0) }, null, null) }, undo)
        } else {
            @Suppress("DEPRECATION")
            val dir = Environment.getExternalStoragePublicDirectory(Environment.DIRECTORY_DOWNLOADS)
            dir.mkdirs()
            val free = uniqueName(safe, dir.list().orEmpty().map { it.lowercase() }.toSet()) ?: throw IOException("too many files with this name")
            val f = File(dir, free)
            Save(f.outputStream(), { MediaScannerConnection.scanFile(ctx, arrayOf(f.path), null, null) }, { f.delete() })
        }
        return ids.incrementAndGet().also { saves[it] = save }
    }

    fun write(id: Int, data: ByteArray) = (saves[id] ?: throw IOException("no such file")).out.write(data)

    fun end(id: Int) {
        val s = saves.remove(id) ?: throw IOException("no such file")
        try {
            s.out.close()
            s.done()
        } catch (e: Exception) {
            s.undo()
            throw e
        }
    }

    fun drop(id: Int) {
        val s = saves.remove(id) ?: return
        try { s.out.close() } catch (_: IOException) {}
        s.undo()
    }

    /** The page that was saving is gone. */
    fun dropAll() { for (id in saves.keys.toList()) drop(id) }
}

/** The "sysinfo" lines. */
fun deviceFacts(ctx: Context, screen: ScreenCapturer): List<Pair<String, String>> {
    fun gb(b: Long) = String.format(Locale.US, "%.1f", b / 1e9)
    val mem = ActivityManager.MemoryInfo().also { ctx.getSystemService(ActivityManager::class.java).getMemoryInfo(it) }
    val disk = StatFs(Environment.getDataDirectory().path)
    val out = mutableListOf(
        "Device" to "${Build.MANUFACTURER} ${Build.MODEL}".trim(),
        "Android" to "${Build.VERSION.RELEASE} (API ${Build.VERSION.SDK_INT})",
        "Screen" to "${screen.realW}x${screen.realH}",
        "Memory" to "${gb(mem.availMem)} of ${gb(mem.totalMem)} GB free",
        "Storage" to "${gb(disk.availableBytes)} of ${gb(disk.totalBytes)} GB free",
    )
    // the sticky broadcast: no receiver is registered
    ctx.registerReceiver(null, IntentFilter(Intent.ACTION_BATTERY_CHANGED))?.let {
        val level = it.getIntExtra(BatteryManager.EXTRA_LEVEL, -1)
        val scale = it.getIntExtra(BatteryManager.EXTRA_SCALE, -1)
        if (level >= 0 && scale > 0) {
            val charging = it.getIntExtra(BatteryManager.EXTRA_STATUS, -1) == BatteryManager.BATTERY_STATUS_CHARGING
            out.add("Battery" to "${level * 100 / scale} %" + if (charging) ", charging" else "")
        }
    }
    ctx.packageManager.getPackageInfo(ctx.packageName, 0).versionName?.let { out.add("MyDesk" to it) }
    return out
}
