package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetAddress
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit

private class MemStore : FileStore {
    class Item(val name: String, var data: ByteArray?) { val children = ArrayList<Item>() } // data null = folder
    val top = ArrayList<Item>()
    private val refs = java.util.concurrent.ConcurrentHashMap<String, Item>()

    private fun node(i: Item): FsNode {
        val ref = System.identityHashCode(i).toString().also { refs[it] = i }
        return FsNode(i.name, i.data == null, (i.data?.size ?: 0).toLong(), 1, ref)
    }
    override fun roots() = top.map { node(it) }
    override fun list(dir: FsNode) = refs[dir.ref]!!.children.map { node(it) }
    override fun read(file: FsNode) = ByteArrayInputStream(refs[file.ref]!!.data!!)
    override fun create(dir: FsNode, name: String): Pair<FsNode, java.io.OutputStream> {
        val item = Item(name, ByteArray(0))
        refs[dir.ref]!!.children.add(item)
        return node(item) to object : ByteArrayOutputStream() { override fun close() { item.data = toByteArray() } }
    }
    override fun delete(file: FsNode) {
        val item = refs[file.ref]!!
        fun drop(l: ArrayList<Item>) { l.remove(item); l.forEach { drop(it.children) } }
        drop(top)
    }
}

class FilesTest {
    private val big = ByteArray(SessionFiles.CHUNK * 10 + 5) { (it % 251).toByte() }
    private val store = MemStore().apply {
        val dcim = MemStore.Item("DCIM", null)
        dcim.children.add(MemStore.Item("a.jpg", big))
        dcim.children.add(MemStore.Item("sub", null))
        top.add(dcim)
    }
    private val sent = LinkedBlockingQueue<JSONObject>()
    private val chunks = LinkedBlockingQueue<ByteArray>()
    private val files = SessionFiles(store, { sent.add(it) }, { chunks.add(it) }, {})

    private fun msg(t: String, rid: Int, vararg kv: Pair<String, Any>) =
        files.handle(t, JSONObject().put("rid", rid).also { o -> kv.forEach { o.put(it.first, it.second) } })
    private fun next() = sent.poll(5, TimeUnit.SECONDS) ?: throw AssertionError("nothing sent")
    private fun chunk(rid: Int, data: ByteArray) = files.chunk(byteArrayOf(rid.toByte(), 0, 0, 0) + data)
    private fun names() = store.top[0].children.map { it.name }

    @Test fun lists() {
        msg("fs_list", 1, "path" to "")
        val top = next()
        assertEquals("/", top.getString("sep"))
        assertTrue(top.isNull("parent"))
        assertEquals("DCIM", top.getJSONArray("entries").getJSONObject(0).getString("name"))
        msg("fs_list", 2, "path" to "DCIM")
        val d = next()
        assertEquals("", d.getString("parent"))
        assertEquals("sub", d.getJSONArray("entries").getJSONObject(0).getString("name"), "folders first")
        msg("fs_list", 3, "path" to "DCIM/sub")
        assertEquals("DCIM", next().getString("parent"))
    }

    @Test fun traversalIsRefused() {
        for (p in listOf("..", "DCIM/..", "DCIM/../DCIM", "DCIM/./a.jpg", "/DCIM", "DCIM/", "DCIM//a.jpg", "DCIM/a\u0000", "C:\\x", "other")) {
            msg("fs_list", 1, "path" to p)
            assertEquals("fs_err", next().getString("t"), p)
            msg("fs_get", 2, "path" to p)
            assertEquals("fs_err", next().getString("t"), p)
        }
        msg("fs_put", 3, "dir" to "DCIM/..", "name" to "x", "size" to 1)
        assertEquals("fs_err", next().getString("t"))
        assertEquals("passwd", safeFileName("../../etc/passwd"))
        assertNull(safeFileName("a/.."))
        assertTrue(safeFileName("é".repeat(400) + ".jpg")!!.toByteArray().size <= 200)
    }

    @Test fun downloadWaitsForAcks() {
        msg("fs_get", 4, "path" to "DCIM/a.jpg")
        assertEquals(big.size, next().getInt("size"))
        val got = ByteArrayOutputStream()
        var n = 0
        while (true) got.write((chunks.poll(500, TimeUnit.MILLISECONDS) ?: break).also { n++ }.drop(4).toByteArray())
        assertTrue(got.size() in 1..(128 shl 10), "no more than the window without acks, but ${got.size()}")
        while (got.size() < big.size) {
            msg("fs_ack", 4, "n" to n)
            got.write(chunks.poll(5, TimeUnit.SECONDS)!!.also { n++ }.drop(4).toByteArray())
        }
        assertEquals("fs_end", next().getString("t"))
        assertArrayEquals(big, got.toByteArray())
    }

    @Test fun uploadGetsAUniqueNameAndIsKept() {
        msg("fs_put", 5, "dir" to "DCIM", "name" to "A.JPG", "size" to 3)
        assertEquals("DCIM/A (1).JPG", next().getString("path"))
        chunk(5, byteArrayOf(1, 2, 3))
        assertEquals(1, next().getInt("n"))
        msg("fs_end", 5)
        assertEquals("fs_done", next().getString("t"))
        files.close()
        assertArrayEquals(byteArrayOf(1, 2, 3), store.top[0].children.last().data)
    }

    @Test fun unfinishedUploadsAreDeleted() {
        msg("fs_put", 6, "dir" to "DCIM", "name" to "p", "size" to 9)
        next()
        msg("fs_cancel", 6)
        assertEquals(listOf("a.jpg", "sub"), names())
        msg("fs_put", 7, "dir" to "DCIM", "name" to "q", "size" to 1)
        next()
        chunk(7, byteArrayOf(1, 2))
        assertEquals("more data than announced", next().getString("error"))
        msg("fs_put", 8, "dir" to "DCIM", "name" to "r", "size" to 9)
        next()
        msg("fs_end", 8)
        assertEquals("upload incomplete", next().getString("error"))
        for (i in 10..13) { msg("fs_put", i, "dir" to "DCIM", "name" to "s", "size" to 9); next() }
        msg("fs_put", 14, "dir" to "DCIM", "name" to "s", "size" to 9)
        assertEquals("too many transfers", next().getString("error"))
        files.close()
        assertEquals(listOf("a.jpg", "sub"), names())
        msg("fs_put", 15, "dir" to "DCIM", "name" to "late", "size" to 1)
        assertEquals("fs_err", next().getString("t"))
        assertEquals(listOf("a.jpg", "sub"), names())
    }
}

class DrawWakeSdpTest {
    @Test fun drawingsFadeAndAreLimited() {
        var now = 0L
        val b = DrawBoard { now }
        fun pts(n: Int) = List(n) { floatArrayOf(0f, 0f) }
        b.add("a", pts(2), 1, true)
        b.add("a", pts(2), 2, false)
        b.add("b", pts(1), 0, true)
        assertEquals(listOf(4, 1), b.lines().map { it.points.size }.sortedDescending())
        b.clear("b")
        assertEquals(1, b.lines().size)
        now = 3500
        assertEquals(0.5f, b.lines()[0].alpha)
        now = 4000
        assertTrue(b.lines().isEmpty())
        repeat(300) { b.add("a", pts(1), 0, true) }
        assertEquals(DrawBoard.MAX_STROKES, b.lines().size)
        repeat(100) { b.add("a", pts(64), 0, false) }
        assertEquals(DrawBoard.MAX_POINTS, b.lines().sumOf { it.points.size })
    }

    @Test fun smallScrollsAddUp() {
        val o = OwedScroll()
        fun add(dy: Float) = o.add(0f, dy, 1000f, 2000f)
        repeat(4) { add(0.05f); assertNull(o.take(72f), "a swipe that short is a tap") }
        repeat(3) { add(0.05f) }
        o.add(Float.NaN, 1f, 1000f, 2000f)
        val (x, y) = o.take(72f)!!
        assertEquals(0f, x); assertEquals(84f, y, 0.01f)
        assertNull(o.take(72f), "sent twice")
        repeat(50) { add(-3f) }
        assertEquals(-1200f, o.take(72f)!!.second)
        add(1f); o.clear()
        assertNull(o.take(72f))
    }

    @Test fun wakeSendsAMagicPacket() {
        assertNull(Wake.parseMac("aa:bb:cc:dd:ee"))
        assertNull(Wake.parseMac("aa:bb-cc:dd:ee:ff"))
        assertNull(Wake.parseMac("aa:bb:cc:dd:ee:fg"))
        assertNull(Wake.parseMac("ff:ff:ff:ff:ff:ff"))
        val mac = Wake.parseMac("AA:bb:cc:dd:ee:01")!!
        DatagramSocket(0, InetAddress.getLoopbackAddress()).use { rx ->
            rx.soTimeout = 3000
            assertTrue(Wake.send(mac, listOf(InetAddress.getLoopbackAddress()), rx.localPort))
            val p = DatagramPacket(ByteArray(200), 200)
            rx.receive(p)
            assertEquals(102, p.length)
            assertEquals("ff".repeat(6) + "aabbccddee01".repeat(16), p.data.copyOf(p.length).hex())
        }
    }

    @Test fun opusGetsStereo() {
        val sdp = "a=rtpmap:111 opus/48000/2\r\na=fmtp:111 minptime=10;useinbandfec=1\r\n"
        val out = opusStereo(sdp)
        assertEquals("a=rtpmap:111 opus/48000/2\r\na=fmtp:111 minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1\r\n", out)
        assertEquals(out, opusStereo(out))
    }
}

/** The new messages against a real session: permissions, hello offers, the folders going away. */
class NewMessagesSessionTest {
    private class Sound : SoundOut {
        val calls = LinkedBlockingQueue<Boolean>()
        override fun available() = true
        override fun setOn(on: Boolean) { calls.add(on) }
    }
    private class Input : InputSink by FakeInput() {
        override fun canDraw() = true
    }

    private fun SecureChannel.next(t: String): JSONObject {
        val end = System.currentTimeMillis() + 8000
        while (System.currentTimeMillis() < end) {
            val (i, d) = try { recv(500) } catch (e: PipeTimeoutException) { continue }
            if (i == Mdp.INNER_JSON) JSONObject(String(d)).takeIf { it.getString("t") == t }?.let { return it }
        }
        throw AssertionError("no $t")
    }

    @Test fun offeredAndPermitted() {
        val store = FakeStore()
        val ident = SoftwareIdentity.generate()
        val sound = Sound()
        val host = MyDeskHost(store, ident, NoRtc, FakeScreen(), FakeJpeg(), Input(), null, FakeUi()) { "Test Phone" }
        val shared = MemStore()
        host.files = shared
        host.sysinfo = { listOf("Device" to "Test") }
        host.wakeTargets = { listOf(InetAddress.getLoopbackAddress()) }
        host.setPassword("correct horse 42")
        fun connect(): Pair<SecureChannel, JSONObject> {
            val (hp, cp) = MemPipe.pair()
            val tc = TestClient("viewer")
            val ai = AuthInfo(true, true, Mdp.unb64(store.get("pass_salt")!!), 210000)
            Thread {
                val (ch, th, hc) = hostHandshake(hp, ident, host.id, "Test Phone", ai, 5000)
                host.authAndServe(ch, th, cleanName(hc.name), "9.9.9.9", ai, hp, null, sound)
            }.apply { isDaemon = true; start() }
            cp.write(tc.helloC())
            val res = tc.finish(cp.read(5000), host.id, cp)
            val auth = res.hello.getJSONObject("auth")
            val key = Mdp.pbkdf2("correct horse 42".toByteArray(), Mdp.unb64(auth.getString("salt")), auth.getInt("iter"), 32)
            res.channel.sendJson(JSONObject().put("t", "auth").put("mode", "password").put("proof", Mdp.b64(Mdp.passwordProof(key, res.th))))
            return res.channel to res.channel.next("auth_ok")
        }

        // nothing shared: no file access, and fs requests are refused
        val (a, okA) = connect()
        assertFalse(okA.getJSONObject("perm").getBoolean("files"))
        val hello = a.next("hello")
        for (k in listOf("audio", "draw", "wake", "sysinfo")) assertTrue(hello.optBoolean(k), k)
        a.sendJson(JSONObject().put("t", "fs_list").put("rid", 1).put("path", ""))
        assertEquals("file access is not permitted", a.next("fs_err").getString("error"))
        a.sendJson(JSONObject().put("t", "audio").put("on", true))
        assertEquals(true, sound.calls.poll(3, TimeUnit.SECONDS))
        a.sendJson(JSONObject().put("t", "sysinfo"))
        assertEquals("Test", a.next("sysinfo").getJSONArray("items").getJSONArray(0).getString(1))
        a.sendJson(JSONObject().put("t", "draw").put("p", JSONArray("[[0.5,\"x\"]]")))
        a.sendJson(JSONObject().put("t", "draw").put("p", JSONArray("[[-1,2]]")).put("c", 2).put("new", true))
        a.sendJson(JSONObject().put("t", "wake").put("mac", "nonsense"))
        assertFalse(a.next("woke").getBoolean("ok"))
        val line = host.board.lines().single()
        assertEquals(listOf(0f, 1f), line.points.single().toList())
        a.sendJson(JSONObject().put("t", "wake").put("mac", "aa:bb:cc:dd:ee:ff"))
        assertTrue(a.next("woke").getBoolean("ok"))
        a.sendJson(JSONObject().put("t", "wake").put("mac", "aa:bb:cc:dd:ee:ff"))
        assertFalse(a.next("woke").getBoolean("ok"), "once a second")

        a.sendJson(JSONObject().put("t", "switch").put("id", "0234567890").put("code", "K7QM3XPD"))
        a.sendJson(JSONObject().put("t", "switch").put("id", "1234567890").put("code", "K7QM3XPD"))
        a.sendJson(JSONObject().put("t", "sysinfo"))
        a.next("sysinfo")
        assertEquals("1234567890", JSONObject(host.stateJson()).getJSONArray("sessions").getJSONObject(0).getJSONObject("offer").getString("id"))

        shared.top.add(MemStore.Item("DCIM", null))
        host.foldersChanged()
        val (b, okB) = connect()
        assertTrue(okB.getJSONObject("perm").getBoolean("files"))
        assertEquals("DCIM", JSONObject(host.stateJson()).getJSONArray("folders").getString(0))
        b.sendJson(JSONObject().put("t", "fs_put").put("rid", 2).put("dir", "DCIM").put("name", "half").put("size", 5))
        b.next("fs_put_r")
        shared.top.clear()
        host.foldersChanged()
        assertFalse(b.next("perm").getJSONObject("perm").getBoolean("files"))
        host.stop()
    }
}
