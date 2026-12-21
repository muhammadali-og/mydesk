plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "com.mydesk.app"
    compileSdk = 35

    defaultConfig {
        applicationId = "com.mydesk.app"
        minSdk = 26
        targetSdk = 35
        versionCode = 1
        versionName = "1.0"
    }

    buildTypes {
        release {
            isMinifyEnabled = false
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
tasks.matching { it.name.startsWith("lintVital") || it.name.startsWith("lintAnalyze") || it.name.endsWith("LintReportModel") }.configureEach { dependsOn(copyWebAssets) }

dependencies {
    implementation(project(":core"))
    implementation("io.getstream:stream-webrtc-android:1.3.10")
    implementation("androidx.webkit:webkit:1.14.0")
    implementation("androidx.core:core-ktx:1.16.0")
    implementation("androidx.appcompat:appcompat:1.7.1")
    implementation("androidx.activity:activity-ktx:1.10.1")
}
