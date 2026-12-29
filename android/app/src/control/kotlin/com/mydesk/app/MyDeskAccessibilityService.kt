package com.mydesk.app

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.accessibilityservice.GestureDescription.StrokeDescription
import android.graphics.Canvas
import android.graphics.Paint
import android.graphics.Path
import android.graphics.PixelFormat
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.os.Bundle
import android.view.View
import android.view.ViewConfiguration
import android.view.WindowManager
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import com.mydesk.core.DrawBoard
import com.mydesk.core.InputSink
import com.mydesk.core.OwedScroll
import kotlin.math.abs
import kotlin.math.hypot

class MyDeskAccessibilityService : AccessibilityService() {
    override fun onServiceConnected() {
        instance = this
        AppCore.fire("changed")
    }

    // ---------------- viewers' drawings (main thread) ----------------

    private var overlay: View? = null

    /** Shows [board] over everything; the window only exists while something is on it. */
    fun showDrawing(board: DrawBoard, screen: ScreenCapturer) {
        overlay?.let { it.invalidate(); return }
        if (board.lines().isEmpty()) return
        val view = DrawView(board, screen)
        val lp = WindowManager.LayoutParams(
            WindowManager.LayoutParams.MATCH_PARENT, WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
            WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE or
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or WindowManager.LayoutParams.FLAG_LAYOUT_NO_LIMITS,
            PixelFormat.TRANSLUCENT,
        )
        if (Build.VERSION.SDK_INT >= 30) {
            lp.fitInsetsTypes = 0
            lp.layoutInDisplayCutoutMode = WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_ALWAYS
        } else if (Build.VERSION.SDK_INT >= 28) {
            lp.layoutInDisplayCutoutMode = WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_SHORT_EDGES
        }
        try {
            getSystemService(WindowManager::class.java).addView(view, lp)
            overlay = view
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "drawing overlay: ${e.message}")
        }
    }

    private fun removeDrawing() {
        overlay?.let { try { getSystemService(WindowManager::class.java).removeView(it) } catch (_: Exception) {} }
        overlay = null
    }

    private inner class DrawView(private val board: DrawBoard, private val screen: ScreenCapturer) : View(this) {
        private val paint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = 6 * resources.displayMetrics.density
            strokeCap = Paint.Cap.ROUND
            strokeJoin = Paint.Join.ROUND
        }
        private val origin = IntArray(2)
        private val path = Path()

        override fun onDraw(canvas: Canvas) {
            val lines = board.lines()
            if (lines.isEmpty()) {
                post { if (board.lines().isEmpty()) removeDrawing() else invalidate() }
                return
            }
            getLocationOnScreen(origin)
            fun x(p: FloatArray) = p[0] * screen.realW - origin[0]
            fun y(p: FloatArray) = p[1] * screen.realH - origin[1]
            for (l in lines) {
                paint.color = DRAW_COLORS[l.color]
                paint.alpha = (l.alpha * 255).toInt()
                val first = l.points[0]
                if (l.points.size == 1) { canvas.drawPoint(x(first), y(first), paint); continue }
                path.rewind()
                path.moveTo(x(first), y(first))
                for (p in l.points) path.lineTo(x(p), y(p))
                canvas.drawPath(path, paint)
            }
            postInvalidateDelayed(50)
        }
    }

    override fun onUnbind(intent: android.content.Intent?): Boolean {
        removeDrawing()
        if (instance === this) instance = null
        AppCore.fire("changed")
        return super.onUnbind(intent)
    }

    override fun onDestroy() {
        removeDrawing()
        if (instance === this) instance = null
        super.onDestroy()
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {}
    override fun onInterrupt() {}

    companion object {
        private val DRAW_COLORS = intArrayOf(0xFFE5484D.toInt(), 0xFFF5B800.toInt(), 0xFF30A46C.toInt(), 0xFF3E63DD.toInt())
        @Volatile var instance: MyDeskAccessibilityService? = null
    }
}

/** The standard APK has false (src/standard). */
const val CONTROLLABLE = true
/** What this build's APK has behind its version in the name of the release file. */
const val APK_SUFFIX = "-phone-control"

/** InputSink backed by the accessibility service. Coordinates arrive in ScreenSource pixels. */
class AccessibilityInput(private val cap: ScreenCapturer) : InputSink {
    private val main = Handler(Looper.getMainLooper())
    private val lock = Any()

    // pointer state (real display pixels)
    private var pressed = false
    private var dragging = false
    private var downX = 0f
    private var downY = 0f
    private var downT = 0L
    private var lastX = 0f // end of the last dispatched stroke segment
    private var lastY = 0f
    private var lastT = 0L
    private var tgtX = 0f
    private var tgtY = 0f
    private var posX = -1f // last pointer position, used as the scroll anchor
    private var posY = -1f
    private var upRequested = false
    private var inFlight = false
    private var stroke: StrokeDescription? = null

    // Android runs one gesture at a time and ends it when the next one starts
    private val owed = OwedScroll()
    private var playing: Any? = null // the tap or swipe that runs now
    private var playingAt = 0L

    override fun available(): Boolean = MyDeskAccessibilityService.instance != null

    override fun canDraw(): Boolean = available()

    override fun drawing(board: DrawBoard) {
        main.post { svc()?.showDrawing(board, cap) }
    }

    override fun lock(): Boolean = Build.VERSION.SDK_INT >= 28 &&
        svc()?.performGlobalAction(AccessibilityService.GLOBAL_ACTION_LOCK_SCREEN) == true

    private fun svc() = MyDeskAccessibilityService.instance

    private fun sx(x: Float) = (x * cap.realW / cap.width.toFloat()).coerceIn(0f, cap.realW - 1f)
    private fun sy(y: Float) = (y * cap.realH / cap.height.toFloat()).coerceIn(0f, cap.realH - 1f)

    // ------------------------------------------------------------------ pointer

    override fun pointer(x: Float, y: Float, action: String) {
        val s = svc() ?: return
        val px = sx(x)
        val py = sy(y)
        synchronized(lock) {
            posX = px; posY = py
            if (action != "move") owed.clear()
            when (action) {
                "click" -> tap(s, px, py, 50)
                "dblclick" -> { tap(s, px, py, 40); main.postDelayed({ synchronized(lock) { if (!pressed) svc()?.let { tap(it, px, py, 40) } } }, 150) }
                "rightclick" -> tap(s, px, py, 700) // long press
                "down" -> {
                    resetDrag()
                    pressed = true
                    downX = px; downY = py; downT = SystemClock.uptimeMillis()
                }
                "move" -> if (pressed) {
                    if (!dragging) {
                        if (hypot(px - downX, py - downY) > SLOP) {
                            dragging = true
                            lastX = downX; lastY = downY; lastT = downT
                            tgtX = px; tgtY = py
                            pump(s, first = true)
                        }
                    } else {
                        tgtX = px; tgtY = py
                        pump(s, first = false)
                    }
                }
                "up" -> if (pressed) {
                    pressed = false
                    if (!dragging) {
                        val held = (SystemClock.uptimeMillis() - downT).coerceIn(40, 1000)
                        tap(s, downX, downY, held)
                    } else {
                        tgtX = px; tgtY = py
                        upRequested = true
                        pump(s, first = false)
                    }
                }
            }
        }
    }

    private fun resetDrag() {
        pressed = false; dragging = false; upRequested = false; inFlight = false; stroke = null
    }

    private fun tap(s: MyDeskAccessibilityService, x: Float, y: Float, dur: Long) {
        play(s, Path().apply { moveTo(x, y) }, dur)
    }

    /** A gesture in one piece, then the scrolling that waited for its end; caller holds [lock]. */
    private fun play(s: MyDeskAccessibilityService, path: Path, dur: Long) {
        val cb = object : AccessibilityService.GestureResultCallback() {
            override fun onCompleted(g: GestureDescription?) = over()
            override fun onCancelled(g: GestureDescription?) = over()
            private fun over() = synchronized(lock) {
                if (playing === this) {
                    playing = null
                    svc()?.let { swipe(it) }
                }
            }
        }
        playing = cb
        playingAt = SystemClock.uptimeMillis()
        if (!s.dispatchGesture(GestureDescription.Builder().addStroke(StrokeDescription(path, 0, dur)).build(), cb, null)) playing = null
    }

    /** Dispatch the next continued stroke segment; caller holds [lock]. */
    private fun pump(s: MyDeskAccessibilityService, first: Boolean) {
        if (inFlight) return
        val now = SystemClock.uptimeMillis()
        val moved = abs(tgtX - lastX) > 0.5f || abs(tgtY - lastY) > 0.5f
        if (!first && !moved && !upRequested) return
        val path = Path().apply {
            moveTo(lastX, lastY)
            if (moved) lineTo(tgtX, tgtY)
        }
        val dur = (now - lastT).coerceIn(16, 200)
        val willContinue = !upRequested
        val st = if (first || stroke == null) StrokeDescription(path, 0, dur, willContinue)
        else stroke!!.continueStroke(path, 0, dur, willContinue)
        stroke = st
        inFlight = true
        lastX = tgtX; lastY = tgtY; lastT = now
        val ending = upRequested
        val ok = s.dispatchGesture(GestureDescription.Builder().addStroke(st).build(), object : android.accessibilityservice.AccessibilityService.GestureResultCallback() {
            override fun onCompleted(g: GestureDescription?) {
                synchronized(lock) {
                    if (stroke !== st) return // the next drag has begun, and this is not its end
                    inFlight = false
                    if (ending) { dragging = false; upRequested = false; stroke = null } else svc()?.let { pump(it, first = false) }
                }
            }
            override fun onCancelled(g: GestureDescription?) {
                synchronized(lock) { if (stroke === st) resetDrag() }
            }
        }, null)
        if (!ok) resetDrag()
        if (ending && ok) { pressed = false }
    }

    // ------------------------------------------------------------------ scroll

    override fun scroll(dx: Float, dy: Float) {
        val s = svc() ?: return
        synchronized(lock) {
            if (pressed || inFlight) return
            owed.add(dx, dy, cap.realW.toFloat(), cap.realH.toFloat())
            swipe(s)
        }
    }

    /** Scrolls all that is owed in one swipe, once nothing else runs; caller holds [lock]. */
    private fun swipe(s: MyDeskAccessibilityService) {
        if (pressed || inFlight || (playing != null && SystemClock.uptimeMillis() - playingAt < STUCK_MS)) return
        val (vx, vy) = owed.take(3f * ViewConfiguration.get(s).scaledTouchSlop) ?: return
        val w = cap.realW.toFloat()
        val h = cap.realH.toFloat()
        // at the pointer, but whole and away from the edges, where Android takes a swipe for Back or Home
        val cx = (if (posX >= 0) posX else w / 2).coerceIn(w * 0.1f + abs(vx) / 2, w * 0.9f - abs(vx) / 2)
        val cy = (if (posY >= 0) posY else h / 2).coerceIn(h * 0.1f + abs(vy) / 2, h * 0.9f - abs(vy) / 2)
        // positive dy = content scrolls down = finger moves up
        play(s, Path().apply { moveTo(cx + vx / 2, cy + vy / 2); lineTo(cx - vx / 2, cy - vy / 2) }, 220)
    }

    // ------------------------------------------------------------------ keyboard

    private fun focusedEditable(s: AccessibilityService): AccessibilityNodeInfo? =
        s.rootInActiveWindow?.findFocus(AccessibilityNodeInfo.FOCUS_INPUT)
            ?.takeIf { it.refresh() && it.isEditable } // the text as it is now: several edits can come at once

    private class Edit(val node: AccessibilityNodeInfo, val text: String, val start: Int, val end: Int)

    private fun edit(s: AccessibilityService): Edit? {
        val n = focusedEditable(s) ?: return null
        val cur = if (n.isShowingHintText) "" else n.text?.toString() ?: ""
        var st = n.textSelectionStart
        var en = n.textSelectionEnd
        if (st < 0 || en < 0) { st = cur.length; en = cur.length }
        if (st > en) { val t = st; st = en; en = t }
        return Edit(n, cur, st.coerceIn(0, cur.length), en.coerceIn(0, cur.length))
    }

    private fun select(n: AccessibilityNodeInfo, start: Int, end: Int) {
        n.performAction(AccessibilityNodeInfo.ACTION_SET_SELECTION, Bundle().apply {
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_START_INT, start)
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_END_INT, end)
        })
    }

    private fun setText(n: AccessibilityNodeInfo, text: String, caret: Int) {
        val b = Bundle().apply { putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text) }
        n.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, b)
        select(n, caret, caret)
    }

    override fun edit(k: String) {
        val e = edit(svc() ?: return) ?: return
        when (k) {
            "a" -> select(e.node, 0, e.text.length)
            "c" -> e.node.performAction(AccessibilityNodeInfo.ACTION_COPY)
            "x" -> e.node.performAction(AccessibilityNodeInfo.ACTION_CUT)
            "v" -> e.node.performAction(AccessibilityNodeInfo.ACTION_PASTE)
        }
    }

    override fun text(s: String) {
        val svc = svc() ?: return
        if (s.isEmpty()) return
        val e = edit(svc) ?: return
        setText(e.node, e.text.substring(0, e.start) + s + e.text.substring(e.end), e.start + s.length)
    }

    private fun backspace(svc: AccessibilityService, forward: Boolean) {
        val e = edit(svc) ?: return
        if (e.start != e.end) {
            setText(e.node, e.text.substring(0, e.start) + e.text.substring(e.end), e.start)
            return
        }
        if (!forward && e.start > 0) {
            val from = e.text.offsetByCodePoints(e.start, -1)
            setText(e.node, e.text.substring(0, from) + e.text.substring(e.start), from)
        } else if (forward && e.start < e.text.length) {
            val to = e.text.offsetByCodePoints(e.start, 1)
            setText(e.node, e.text.substring(0, e.start) + e.text.substring(to), e.start)
        }
    }

    private fun moveCaret(svc: AccessibilityService, delta: Int) {
        val e = edit(svc) ?: return
        val np = (e.end + delta).coerceIn(0, e.text.length)
        select(e.node, np, np)
    }

    private fun enter(svc: AccessibilityService) {
        val n = focusedEditable(svc) ?: return
        if (Build.VERSION.SDK_INT >= 30 &&
            n.performAction(AccessibilityNodeInfo.AccessibilityAction.ACTION_IME_ENTER.id)
        ) return
        if (n.isMultiLine) text("\n")
    }

    override fun key(name: String) {
        val s = svc() ?: return
        when (name) {
            "Back", "Escape" -> s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_BACK)
            "Home", "Meta", "OS", "Super" -> s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_HOME)
            "MoveHome" -> focusedEditable(s)?.let { select(it, 0, 0) } ?: key("Home")
            "Recents", "AppSwitch" -> s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_RECENTS)
            "Notifications" -> s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_NOTIFICATIONS)
            "QuickSettings" -> s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_QUICK_SETTINGS)
            "PowerDialog" -> s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_POWER_DIALOG)
            "LockScreen" -> if (Build.VERSION.SDK_INT >= 28) s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_LOCK_SCREEN)
            "Screenshot" -> if (Build.VERSION.SDK_INT >= 28) s.performGlobalAction(AccessibilityService.GLOBAL_ACTION_TAKE_SCREENSHOT)
            "Enter" -> enter(s)
            "Backspace" -> backspace(s, false)
            "Delete" -> backspace(s, true)
            "Space" -> text(" ")
            "ArrowLeft" -> moveCaret(s, -1)
            "ArrowRight" -> moveCaret(s, 1)
            "ArrowUp" -> scroll(0f, -1f)
            "ArrowDown" -> scroll(0f, 1f)
            "PageUp" -> scroll(0f, -4f)
            "PageDown" -> scroll(0f, 4f)
            else -> if (name.codePointCount(0, name.length) == 1) text(name)
        }
    }

    companion object {
        private const val SLOP = 16f
        private const val STUCK_MS = 2000L // longer than any gesture: a service that was switched off never says that one ended
    }
}
