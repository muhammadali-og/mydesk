package com.mydesk.core

/**
 * Passwords that attackers try first (port of host/password.go: same rules and word list). ID-only access means
 * anyone who knows the ID may guess, so length alone is not enough.
 */
object WeakPassword {
    const val MESSAGE = "That password is one of the first an attacker tries. Use a few unrelated words, or mix words and numbers that mean nothing together."

    /** Compared after undoing "pa55w0rd" style letters and cutting digits and symbols off both ends ("" = only those). */
    private val COMMON = ("password passwords passwort mypassword passwordpassword passw pass letmein letmeinnow welcome welcometo " +
        "admin administrator administrador root user guest login master changeme default secret iloveyou " +
        "sunshine princess football baseball superman batman monkey dragon shadow michael trustno whatever " +
        "computer internet windows microsoft samsung google facebook mydesk mydeskmydesk anydesk teamviewer remote " +
        "remotedesktop unattended qwerty qwertyqwerty azerty qazwsx qazwsxedc zaqxsw asdf test testtest testing abcabcabc")
        .split(' ').toSet() + ""

    private const val LEET_FROM = "@431!0\$57"
    private const val LEET_TO = "aaeiiosst"

    /** A common word with digits around it, a keyboard or number run, or too few different characters. */
    fun isWeak(pw: String): Boolean {
        // code points throughout: letters outside the BMP must count as letters
        val rs = pw.codePoints().map { Character.toLowerCase(it) }.toArray()
        var breaks = 0
        for (i in 1 until rs.size) if (!nextKey(rs[i - 1], rs[i])) breaks++
        if (rs.distinct().size < 5 || breaks <= 2) return true
        if (pw.codePoints().allMatch { Character.isDigit(it) }) return rs.size < 14 // phone numbers, dates
        fun edge(c: Int) = !Character.isLetter(c) && c != '@'.code && c != '$'.code
        val core = StringBuilder()
        for (c in rs.dropWhile(::edge).dropLastWhile(::edge)) {
            val i = LEET_FROM.indexOf(c.toChar()).takeIf { c < 128 } ?: -1
            val m = if (i >= 0) LEET_TO[i].code else c
            if (Character.isLetter(m)) core.appendCodePoint(m)
        }
        return core.toString() in COMMON
    }

    /** [b] repeats [a], follows it in the alphabet or number row, or sits next to it on the keyboard. */
    private fun nextKey(a: Int, b: Int): Boolean {
        if (a - b in -1..1) return true
        return listOf("qwertyuiop", "asdfghjkl", "zxcvbnm").any { row ->
            val i = row.indexOf(a.toChar()); val j = row.indexOf(b.toChar())
            a < 128 && b < 128 && i >= 0 && j >= 0 && i - j in -1..1
        }
    }
}
