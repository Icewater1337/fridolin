package local.plaudsync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File

/**
 * The Fridolin app is Plaud Sync updated in place (docs/PLAUD.md, "Updates"): Android takes a
 * build as an update only under the same package name, and the pairing, settings and keystore
 * keys belong to that package. Renaming it would strand every installed phone.
 */
class PackageIdTest {
    @Test
    fun packageIdStaysPlaudSyncs() {
        assertEquals("local.plaudsync", BuildConfig.APPLICATION_ID)
    }

    @Test
    fun buildFileAndManifestKeepWhatUpdatesDependOn() {
        // Gradle runs unit tests in the module's folder (app/).
        val gradle = File("build.gradle").readText()
        assertTrue(gradle.contains("applicationId 'local.plaudsync'"))
        assertTrue("no signing config of its own: builds keep the builder's debug key", !gradle.contains("signingConfig"))
        val manifest = File("src/main/AndroidManifest.xml").readText()
        assertTrue(manifest.contains("android:authorities=\"\${applicationId}.logs\""))
        assertTrue("the launcher stays .MainActivity, so home-screen shortcuts survive", manifest.contains("android:name=\".MainActivity\""))
    }
}
