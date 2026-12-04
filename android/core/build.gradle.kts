plugins {
    id("org.jetbrains.kotlin.jvm")
}

kotlin {
    compilerOptions { jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17) }
}
java {
    sourceCompatibility = JavaVersion.VERSION_17
    targetCompatibility = JavaVersion.VERSION_17
}
tasks.withType<JavaCompile>().configureEach { options.release.set(17) }

dependencies {
    api("com.squareup.okhttp3:okhttp:4.12.0")
    api("org.json:json:20240303")
    testImplementation(platform("org.junit:junit-bom:5.11.4"))
    testImplementation("org.junit.jupiter:junit-jupiter")
    testRuntimeOnly("org.junit.platform:junit-platform-launcher")
}

tasks.test {
    useJUnitPlatform {
        // Live tests hit public brokers; skip with -PskipLive
        if (project.hasProperty("skipLive")) excludeTags("live")
    }
    testLogging { events("passed", "failed", "skipped"); showStandardStreams = false }
}
