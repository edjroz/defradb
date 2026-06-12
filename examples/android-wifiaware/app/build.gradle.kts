plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "network.source.wifiaware"
    compileSdk = 35

    defaultConfig {
        applicationId = "network.source.wifiaware.demo"
        minSdk = 26 // Wi-Fi Aware requires Android 8.0 (API 26)
        targetSdk = 35
        versionCode = 1
        versionName = "0.1"
        ndk {
            // Must match the ABIs produced by tools/scripts/build-c-shared-android.sh
            abiFilters += listOf("arm64-v8a", "x86_64")
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions {
        jvmTarget = "17"
    }
}

dependencies {
    implementation("net.java.dev.jna:jna:5.14.0@aar")
    implementation("androidx.appcompat:appcompat:1.7.0")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.8.1")
}
