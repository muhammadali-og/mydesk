pluginManagement {
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}
dependencyResolutionManagement {
    repositories {
        google()
        mavenCentral()
    }
}
rootProject.name = "mydesk-android"
include(":core")
// :app is created by the app module owner; don't break :core builds while it's absent.
if (file("app/build.gradle.kts").exists() || file("app/build.gradle").exists()) include(":app")
