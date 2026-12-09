@file:Suppress("DEPRECATION")

package com.flowdav.app

import android.content.Context
import android.content.SharedPreferences
import android.util.Log
import androidx.security.crypto.EncryptedSharedPreferences
import androidx.security.crypto.MasterKey
import java.security.KeyStore

/**
 * Encrypted preferences (config URI, master password, last-run parameters).
 * androidx.security-crypto is deprecated upstream but kept deliberately
 * (Keystore-backed, `allowBackup=false`); the file-scoped suppression above
 * cannot hide warnings elsewhere.
 */
object PrefsStore {
    private const val PREFS_NAME = "flowdav"
    private const val TAG = "PrefsStore"
    private const val OPEN_ATTEMPTS = 3
    private const val OPEN_RETRY_DELAY_MS = 50L

    // Default alias used by MasterKey when none is set explicitly.
    private const val MASTER_KEY_ALIAS = "_androidx_security_master_key_"

    const val PREF_URI = "config_uri"
    const val PREF_PASSWORD = "password"
    const val PREF_PASSWORD_CONFIG = "password_config"
    const val PREF_MODE_MANUAL = "mode_manual"
    const val PREF_BOOT_AUTOSTART = "boot_autostart"
    const val PREF_BATTERY_ASKED = "battery_asked"

    @Volatile
    private var instance: SharedPreferences? = null

    fun get(context: Context): SharedPreferences {
        instance?.let { return it }
        return synchronized(this) {
            instance ?: create(context.applicationContext).also { instance = it }
        }
    }

    private fun create(context: Context): SharedPreferences {
        var last: Exception? = null
        // A cold Keystore can fail transiently; retry briefly before discarding state.
        repeat(OPEN_ATTEMPTS) { attempt ->
            try {
                return open(context)
            } catch (e: Exception) {
                last = e
                if (attempt < OPEN_ATTEMPTS - 1) {
                    Thread.sleep(OPEN_RETRY_DELAY_MS * (attempt + 1))
                }
            }
        }

        // Drop the unreadable file first; resetting the Keystore key is the last resort.
        Log.w(TAG, "encrypted prefs unreadable, recreating file", last)
        context.deleteSharedPreferences(PREFS_NAME)
        try {
            return open(context)
        } catch (e: Exception) {
            // The key itself is unusable (lost or StrongBox reset).
            Log.w(TAG, "encrypted prefs key unusable, resetting key", e)
            try {
                KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
                    .takeIf { it.containsAlias(MASTER_KEY_ALIAS) }
                    ?.deleteEntry(MASTER_KEY_ALIAS)
            } catch (ke: Exception) {
                Log.w(TAG, "keystore reset failed", ke)
            }
            return open(context)
        }
    }

    private fun open(context: Context): SharedPreferences {
        val masterKey = MasterKey.Builder(context)
            .setKeyScheme(MasterKey.KeyScheme.AES256_GCM)
            .build()
        return EncryptedSharedPreferences.create(
            context,
            PREFS_NAME,
            masterKey,
            EncryptedSharedPreferences.PrefKeyEncryptionScheme.AES256_SIV,
            EncryptedSharedPreferences.PrefValueEncryptionScheme.AES256_GCM
        )
    }
}
