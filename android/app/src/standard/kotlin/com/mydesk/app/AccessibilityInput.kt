package com.mydesk.app

import com.mydesk.core.InputSink

/** This APK can show its screen, not be controlled: see src/control/AndroidManifest.xml. */
const val CONTROLLABLE = false
/** What this build's APK has behind its version in the name of the release file. */
const val APK_SUFFIX = ""

class AccessibilityInput(@Suppress("UNUSED_PARAMETER") cap: ScreenCapturer) : InputSink {
    override fun available() = false
    override val controllable get() = false
    override fun pointer(x: Float, y: Float, action: String) {}
    override fun scroll(dx: Float, dy: Float) {}
    override fun text(s: String) {}
    override fun key(name: String) {}
}
