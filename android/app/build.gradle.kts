plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

// One version for every platform: AppVersion in installer/mydesk.iss (3.1.0 -> versionCode 30100).
val appVersion = Regex("#define AppVersion \"([^\"]+)\"").find(rootProject.file("../installer/mydesk.iss").readText())!!.groupValues[1]
// Release signing key, outside the repo: MYDESK_KEYSTORE (path) and MYDESK_KEYSTORE_PASSWORD.
val releaseKeystore: String? = System.getenv("MYDESK_KEYSTORE")

android {
    namespace = "com.mydesk.app"
    compileSdk = 35

    defaultConfig {
        applicationId = "com.mydesk.app"
        minSdk = 26
        targetSdk = 35
        versionCode = appVersion.split(".").fold(0) { acc, part -> acc * 100 + part.toInt() }
        versionName = appVersion
    }

    signingConfigs {
        create("release") {
            if (releaseKeystore != null) {
                storeFile = file(releaseKeystore)
                storePassword = System.getenv("MYDESK_KEYSTORE_PASSWORD")
                keyAlias = "mydesk"
                keyPassword = System.getenv("MYDESK_KEYSTORE_PASSWORD")
            }
        }
    }

    // standard: what almost everyone needs. control: lets others control this phone; Play Protect
    // blocks that one in many countries. Same app and key: one installs over the other.
    flavorDimensions += "control"
    productFlavors {
        create("standard") { isDefault = true }
        create("control")
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            if (releaseKeystore != null) signingConfig = signingConfigs.getByName("release")
        }
    }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlin {
        compilerOptions { jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17) }
    }
    packaging {
        jniLibs.useLegacyPackaging = false
    }
    sourceSets["main"].assets.srcDir(layout.buildDirectory.dir("generated/webAssets"))
}

// Bundle the web UI (clientweb/*, minus Node tests) under assets/web/.
val copyWebAssets by tasks.registering(Copy::class) {
    from(rootProject.file("../clientweb")) { exclude("**/*.test.mjs") }
    into(layout.buildDirectory.dir("generated/webAssets/web"))
}
tasks.matching { it.name.startsWith("merge") && it.name.endsWith("Assets") }.configureEach { dependsOn(copyWebAssets) }
tasks.matching { it.name.contains("lint", ignoreCase = true) }.configureEach { dependsOn(copyWebAssets) }

dependencies {
    implementation(project(":core"))
    implementation("io.getstream:stream-webrtc-android:1.3.10")
    implementation("androidx.webkit:webkit:1.14.0")
    implementation("androidx.core:core-ktx:1.16.0")
    implementation("androidx.appcompat:appcompat:1.7.1")
    implementation("androidx.activity:activity-ktx:1.10.1")
}
