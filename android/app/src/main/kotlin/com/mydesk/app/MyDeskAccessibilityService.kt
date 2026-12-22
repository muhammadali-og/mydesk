package com.mydesk.app

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.accessibilityservice.GestureDescription.StrokeDescription
import android.graphics.Path
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.os.Bundle
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import com.mydesk.core.InputSink
import kotlin.math.abs
import kotlin.math.hypot

class MyDeskAccessibilityService : AccessibilityService() {
    override fun onServiceConnected() {
        instance = this
        AppCore.fire("changed")
    }

    override fun onUnbind(intent: android.content.Intent?): Boolean {
        if (instance === this) instance = null
        AppCore.fire("changed")
        return super.onUnbind(intent)
    }

    override fun onDestroy() {
        if (instance === this) instance = null
        super.onDestroy()
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {}
    override fun onInterrupt() {}

    companion object {
        @Volatile var instance: MyDeskAccessibilityService? = null
    }
}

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

    override fun available(): Boolean = MyDeskAccessibilityService.instance != null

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
            when (action) {
                "click" -> tap(s, px, py, 50)
                "dblclick" -> { tap(s, px, py, 40); main.postDelayed({ svc()?.let { tap(it, px, py, 40) } }, 150) }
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
        val p = Path().apply { moveTo(x, y) }
        s.dispatchGesture(GestureDescription.Builder().addStroke(StrokeDescription(p, 0, dur)).build(), null, null)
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
                    inFlight = false
                    if (ending) { dragging = false; upRequested = false; stroke = null } else svc()?.let { pump(it, first = false) }
                }
            }
            override fun onCancelled(g: GestureDescription?) {
                synchronized(lock) { resetDrag() }
            }
        }, null)
        if (!ok) resetDrag()
        if (ending && ok) { pressed = false }
    }

    // ------------------------------------------------------------------ scroll

    override fun scroll(dx: Float, dy: Float) {
        val s = svc() ?: return
        val w = cap.realW.toFloat()
        val h = cap.realH.toFloat()
        val cx = (if (posX >= 0) posX else w / 2).coerceIn(w * 0.1f, w * 0.9f)
        val cy = (if (posY >= 0) posY else h / 2).coerceIn(h * 0.15f, h * 0.85f)
        // positive dy = content scrolls down = finger moves up
        val vy = (dy * h * 0.12f).coerceIn(-h * 0.6f, h * 0.6f)
        val vx = (dx * w * 0.12f).coerceIn(-w * 0.6f, w * 0.6f)
        if (vx == 0f && vy == 0f) return
        val p = Path().apply {
            moveTo((cx + vx / 2).coerceIn(1f, w - 1), (cy + vy / 2).coerceIn(1f, h - 1))
            lineTo((cx - vx / 2).coerceIn(1f, w - 1), (cy - vy / 2).coerceIn(1f, h - 1))
        }
        s.dispatchGesture(GestureDescription.Builder().addStroke(StrokeDescription(p, 0, 220)).build(), null, null)
    }

    // ------------------------------------------------------------------ keyboard

    private fun focusedEditable(s: AccessibilityService): AccessibilityNodeInfo? =
        s.rootInActiveWindow?.findFocus(AccessibilityNodeInfo.FOCUS_INPUT)?.takeIf { it.isEditable }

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

    private fun setText(n: AccessibilityNodeInfo, text: String, caret: Int) {
        val b = Bundle().apply { putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text) }
        n.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, b)
        val sel = Bundle().apply {
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_START_INT, caret)
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_END_INT, caret)
        }
        n.performAction(AccessibilityNodeInfo.ACTION_SET_SELECTION, sel)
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
        val sel = Bundle().apply {
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_START_INT, np)
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_END_INT, np)
        }
        e.node.performAction(AccessibilityNodeInfo.ACTION_SET_SELECTION, sel)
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

    companion object { private const val SLOP = 16f }
}
