package org.sagarsetu.app

import android.Manifest
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.activity.viewModels
import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.getValue
import androidx.core.content.FileProvider
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import org.sagarsetu.app.ui.ReportScreen
import org.sagarsetu.app.ui.ReportViewModel
import java.io.File

class MainActivity : ComponentActivity() {
    private val vm: ReportViewModel by viewModels()
    private var pendingCapture: File? = null

    private val locationPermission = registerForActivityResult(ActivityResultContracts.RequestMultiplePermissions()) { granted ->
        if (granted.values.any { it }) vm.locate()
    }
    private val notificationPermission = registerForActivityResult(ActivityResultContracts.RequestPermission()) { }
    private val micPermission = registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        if (granted) vm.toggleVoice()
    }

    // The system camera app takes the photo: no CAMERA permission and no
    // camera library in our APK.
    private val takePicture = registerForActivityResult(ActivityResultContracts.TakePicture()) { ok ->
        val f = pendingCapture
        pendingCapture = null
        if (ok && f != null && f.length() > 0) vm.onPhotoTaken(f) else f?.delete()
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        locationPermission.launch(arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION))
        if (android.os.Build.VERSION.SDK_INT >= 33) notificationPermission.launch(Manifest.permission.POST_NOTIFICATIONS)

        setContent {
            MaterialTheme {
                val form by vm.form.collectAsStateWithLifecycle()
                val recent by vm.recent.collectAsStateWithLifecycle()
                ReportScreen(
                    form = form,
                    recent = recent,
                    onHazard = vm::setHazard,
                    onSeverity = vm::setSeverity,
                    onNote = vm::setNote,
                    onLocate = {
                        locationPermission.launch(arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION))
                    },
                    onTakePhoto = {
                        val f = vm.newCameraFile()
                        pendingCapture = f
                        takePicture.launch(FileProvider.getUriForFile(this, "$packageName.files", f))
                    },
                    onRemovePhoto = vm::removePhoto,
                    onToggleVoice = {
                        if (form.recording) vm.toggleVoice() else micPermission.launch(Manifest.permission.RECORD_AUDIO)
                    },
                    onRemoveVoice = vm::removeVoice,
                    onSubmit = vm::submit,
                )
            }
        }
    }
}
