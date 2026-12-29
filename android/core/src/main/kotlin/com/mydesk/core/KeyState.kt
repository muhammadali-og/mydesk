package com.mydesk.core

/** What a physical key press from the viewer should do on Android. */
sealed class KeyAction {
    data class Text(val s: String) : KeyAction()
    data class Key(val name: String) : KeyAction()
    /** Ctrl+A, C, X or V. */
    data class Edit(val k: String) : KeyAction()
}

/**
 * Turns the viewer's physical key events (`kd`/`ku`) into Android text or named keys.
 * Android has no key injection for third-party apps, so printable keys become text
 * and shortcuts (Ctrl/Alt/Meta held) other than those for copy and paste are ignored instead of typing a stray letter.
 * One instance per session; not thread-safe (input arrives on one thread).
 */
internal class KeyState {
    private val held = HashSet<String>()

    /**
     * @param k  the key as sent by the viewer (letters lower-cased by the viewer)
     * @param ch optional original character (keeps Caps Lock and layout case)
     */
    fun down(k: String, ch: String?): KeyAction? {
        if (k.isEmpty() || k.length > 32) return null
        if (k in MODIFIERS) { held.add(k); return null }
        if (k in IGNORED) return null
        val altGr = "AltGraph" in held || "Control" in held && "Alt" in held // on Windows Ctrl comes along with AltGr
        val chord = !altGr && ("Control" in held || "Alt" in held || "Meta" in held)
        if (single(k)) {
            if (chord) return if (held == CONTROL && k in EDITS) KeyAction.Edit(k) else null
            val c = if (ch != null && single(ch)) ch
                else if ("Shift" in held && k.length == 1 && k[0] in 'a'..'z') k.uppercase()
                else k
            return KeyAction.Text(c)
        }
        if (chord) return null
        return KeyAction.Key(if (k == "Home") "MoveHome" else k) // "Home" is the phone's own button
    }

    fun up(k: String) { held.remove(k) }

    private fun single(s: String) = s.isNotEmpty() && s.codePointCount(0, s.length) == 1

    companion object {
        val EDITS = setOf("a", "c", "x", "v")
        private val CONTROL = setOf("Control")
        private val MODIFIERS = setOf("Shift", "Control", "Alt", "AltGraph", "Meta")
        private val IGNORED = setOf("CapsLock", "NumLock", "ScrollLock", "ContextMenu", "Fn")
    }
}
