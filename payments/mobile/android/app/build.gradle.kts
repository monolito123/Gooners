plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.kotlin.compose)
}

android {
    namespace = "br.com.gooners.pay"
    compileSdk = 37

    defaultConfig {
        applicationId = "br.com.gooners.pay"
        minSdk = 30 // docs/05 §2.1: Android 11, NFC with ISO-DEP
        targetSdk = 37
        versionCode = 1
        versionName = "0.1.0"
        // Certificate pinning of the platform's API host: the SPKI hashes ("sha256/…") of its
        // current key and a backup key, set for release builds with
        // -Pgoonerspay.pins=sha256/AAA…,sha256/BBB… (payments/mobile/README.md).
        buildConfigField("String", "PINNED_HOST", "\"${providers.gradleProperty("goonerspay.pinnedHost").getOrElse("api.goonerspay.com.br")}\"")
        buildConfigField("String", "API_PINS", "\"${providers.gradleProperty("goonerspay.pins").getOrElse("")}\"")
        // The platform's published receipts and transparency keys (hex, comma-separated): when
        // set, statements must be signed by them. Empty in the sandbox, whose keys are throwaway.
        buildConfigField("String", "PLATFORM_KEYS", "\"${providers.gradleProperty("goonerspay.platformKeys").getOrElse("")}\"")
        // Play Integrity (docs/05 §2.4): the Google Cloud project number linked to the app in
        // the Play Console, set for builds Play distributes with -Pgoonerspay.playCloudProject=…
        // Zero: the app asks Play for no tokens (debug builds, side-loaded builds).
        buildConfigField("long", "PLAY_CLOUD_PROJECT", "${providers.gradleProperty("goonerspay.playCloudProject").getOrElse("0").toLong()}L")
    }

    buildTypes {
        debug {
            // The sandbox server an emulator reaches on the host machine.
            buildConfigField("String", "DEFAULT_API_URL", "\"http://10.0.2.2:8080\"")
        }
        release {
            // Release builds pair only over https (MainViewModel.pair): the production API, or
            // -Pgoonerspay.apiUrl=https://… for a certification environment. Matches iOS Release.
            buildConfigField("String", "DEFAULT_API_URL", "\"${providers.gradleProperty("goonerspay.apiUrl").getOrElse("https://api.goonerspay.com.br")}\"")
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    buildFeatures {
        compose = true
        buildConfig = true
    }

    packaging {
        resources.excludes += setOf("META-INF/versions/9/OSGI-INF/MANIFEST.MF", "META-INF/*.kotlin_module")
    }
}

dependencies {
    implementation(project(":core"))
    implementation(libs.secp256k1.jni.android)
    implementation(platform(libs.compose.bom))
    implementation(libs.compose.material3)
    implementation(libs.compose.ui)
    implementation(libs.compose.ui.tooling.preview)
    debugImplementation(libs.compose.ui.tooling)
    implementation(libs.androidx.core.ktx)
    implementation(libs.androidx.activity.compose)
    implementation(libs.androidx.lifecycle.viewmodel.compose)
    implementation(libs.androidx.lifecycle.runtime.compose)
    implementation(libs.androidx.biometric)
    implementation(libs.kotlinx.coroutines.android)
    implementation(libs.zxing.core)
    implementation(libs.zxing.embedded) // the owner's phone reads a new phone's npub QR
    implementation(libs.play.integrity) // a Play Integrity token with each card sale
}
