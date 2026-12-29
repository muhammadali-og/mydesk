package com.mydesk.core

import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test

class KeyStateTest {
    private fun text(s: String) = KeyAction.Text(s)

    @Test fun printableKeysBecomeText() {
        val k = KeyState()
        assertEquals(text("h"), k.down("h", null))
        assertEquals(text(" "), k.down(" ", null))
        assertEquals(text("!"), k.down("!", null))
        assertEquals(text("é"), k.down("é", null))
    }

    @Test fun shiftUppercasesLettersWhenNoCharGiven() {
        val k = KeyState()
        assertNull(k.down("Shift", null))
        assertEquals(text("H"), k.down("h", null))
        k.up("Shift")
        assertEquals(text("h"), k.down("h", null))
    }

    @Test fun originalCharWins() {
        val k = KeyState()
        assertEquals(text("H"), k.down("h", "H")) // Caps Lock on
        assertEquals(text("x"), k.down("x", "xy"), "a multi-char ch is ignored")
    }

    @Test fun shortcutsAreIgnored() {
        val k = KeyState()
        k.down("Control", null)
        assertNull(k.down("s", null))
        assertNull(k.down("Enter", null))
        k.up("Control")
        assertEquals(text("c"), k.down("c", null))
        k.down("Meta", null)
        assertNull(k.down("a", null))
    }

    @Test fun copyAndPasteAreNot() {
        val k = KeyState()
        k.down("Control", null)
        for (c in listOf("a", "c", "x", "v")) assertEquals(KeyAction.Edit(c), k.down(c, null))
        k.down("Shift", null)
        assertNull(k.down("c", null))
    }

    @Test fun altGrStillTypes() {
        val k = KeyState()
        k.down("Control", null); k.down("Alt", null)
        assertEquals(text("@"), k.down("q", "@"))
        k.up("Alt"); k.down("AltGraph", null)
        assertEquals(text("@"), k.down("@", null))
    }

    @Test fun namedKeysPassThrough() {
        val k = KeyState()
        assertEquals(KeyAction.Key("Enter"), k.down("Enter", null))
        assertEquals(KeyAction.Key("Backspace"), k.down("Backspace", null))
        assertEquals(KeyAction.Key("ArrowLeft"), k.down("ArrowLeft", null))
        assertEquals(KeyAction.Key("MoveHome"), k.down("Home", null))
        assertNull(k.down("CapsLock", null))
        assertNull(k.down("", null))
    }
}
