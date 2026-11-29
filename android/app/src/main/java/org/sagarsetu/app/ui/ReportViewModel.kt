package org.sagarsetu.app.ui

import android.app.Application
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.sagarsetu.app.SagarSetuApp
import org.sagarsetu.app.data.ReportStatus
import org.sagarsetu.app.location.Fix
import org.sagarsetu.app.location.Locator
import org.sagarsetu.app.media.PhotoCompressor
import org.sagarsetu.app.media.VoiceRecorder
import org.sagarsetu.app.push.PushRegistrar
import org.sagarsetu.app.report.Attachment
import org.sagarsetu.app.report.Hazard
import org.sagarsetu.app.report.MediaKind
import org.sagarsetu.app.report.ReportDraft
import java.io.File
import java.time.Instant
import java.util.Locale

data class FormState(
    val hazard: Hazard? = null,
    val severity: Int? = null,
    val note: String = "",
    val fix: Fix? = null,
    val locating: Boolean = false,
    val photo: File? = null,
    val voice: File? = null,
    val recording: Boolean = false,
    val submitting: Boolean = false,
    val justSaved: Boolean = false,
) {
    val canSubmit get() = hazard != null && severity != null && fix != null && !submitting && !recording
}

class ReportViewModel(app: Application) : AndroidViewModel(app) {
    private val sagar = app as SagarSetuApp
    private val locator = Locator(app)
    private val recorder = VoiceRecorder(app)
    private val mediaDir = File(app.filesDir, "media").apply { mkdirs() }

    private val _form = MutableStateFlow(FormState())
    val form: StateFlow<FormState> = _form.asStateFlow()

    val recent: StateFlow<List<ReportStatus>> =
        sagar.db.outbox().recent().stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), emptyList())

    fun setHazard(h: Hazard) = _form.update { it.copy(hazard = h, justSaved = false) }
    fun setSeverity(s: Int) = _form.update { it.copy(severity = s) }
    fun setNote(n: String) = _form.update { it.copy(note = n.take(500)) }

    fun locate() {
        if (_form.value.locating) return
        _form.update { it.copy(locating = true) }
        viewModelScope.launch {
            val fix = locator.current()
            _form.update { it.copy(fix = fix ?: it.fix, locating = false) }
            // Keep alert targeting current (rounded to ~1 km inside the registrar).
            if (fix != null) PushRegistrar.onLocation(getApplication(), fix.lat, fix.lon)
        }
    }

    /** A camera output file in app-private storage, for the system camera intent. */
    fun newCameraFile(): File = File(mediaDir, "capture-${System.nanoTime()}.jpg")

    fun onPhotoTaken(raw: File) {
        viewModelScope.launch {
            val out = withContext(Dispatchers.Default) {
                runCatching { PhotoCompressor.compress(raw, File(mediaDir, "photo-${System.nanoTime()}.jpg")) }.getOrNull()
            }
            raw.delete() // the original keeps EXIF and GPS: never keep it
            if (out != null) _form.update { it.copy(photo = out) }
        }
    }

    fun toggleVoice() {
        if (recorder.isRecording) {
            val f = recorder.stop()
            _form.update { it.copy(recording = false, voice = f ?: it.voice) }
        } else {
            runCatching { recorder.start(File(mediaDir, "voice-${System.nanoTime()}.m4a")) }
                .onSuccess { _form.update { it.copy(recording = true) } }
        }
    }

    fun removePhoto() = _form.update { it.photo?.delete(); it.copy(photo = null) }
    fun removeVoice() = _form.update { it.voice?.delete(); it.copy(voice = null) }

    fun submit() {
        val f = _form.value
        if (!f.canSubmit) return
        _form.update { it.copy(submitting = true) }
        viewModelScope.launch {
            val attachments = listOfNotNull(
                f.photo?.let { Attachment(MediaKind.PHOTO, it) },
                f.voice?.let { Attachment(MediaKind.AUDIO, it) },
            )
            sagar.reports.submit(
                ReportDraft(
                    hazard = f.hazard!!, severity = f.severity!!,
                    lat = f.fix!!.lat, lon = f.fix.lon, accuracyM = f.fix.accuracyM,
                    observedAt = Instant.now(), note = f.note.ifBlank { null },
                    lang = Locale.getDefault().language, attachments = attachments,
                ),
            )
            // Keep the location for a quick follow-up report; clear the rest.
            _form.value = FormState(fix = f.fix, justSaved = true)
        }
    }

    override fun onCleared() {
        recorder.stop()
    }
}
