package org.sagarsetu.app.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import org.sagarsetu.app.R
import org.sagarsetu.app.data.OutboxState
import org.sagarsetu.app.data.ReportStatus
import org.sagarsetu.app.report.Hazard

/**
 * One screen, designed for one-handed use in bad conditions: large tap
 * targets, no typing required, and the outbox status visible underneath so
 * the reporter knows whether the report got through.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ReportScreen(
    form: FormState,
    recent: List<ReportStatus>,
    onHazard: (Hazard) -> Unit,
    onSeverity: (Int) -> Unit,
    onNote: (String) -> Unit,
    onLocate: () -> Unit,
    onTakePhoto: () -> Unit,
    onRemovePhoto: () -> Unit,
    onToggleVoice: () -> Unit,
    onRemoveVoice: () -> Unit,
    onSubmit: () -> Unit,
) {
    Scaffold(topBar = { TopAppBar(title = { Text(stringResource(R.string.app_name)) }) }) { padding ->
        LazyColumn(
            modifier = Modifier.padding(padding).padding(horizontal = 16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item { SectionTitle(R.string.what_do_you_see) }
            items(Hazard.entries) { h ->
                FilterChip(
                    selected = form.hazard == h,
                    onClick = { onHazard(h) },
                    label = { Text(stringResource(hazardLabel(h)), style = MaterialTheme.typography.titleMedium) },
                    modifier = Modifier.fillMaxWidth().heightIn(min = 56.dp).testTag("hazard-${h.wire}"),
                )
            }

            item { SectionTitle(R.string.how_serious) }
            item {
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp), modifier = Modifier.fillMaxWidth()) {
                    (1..4).forEach { s ->
                        FilterChip(
                            selected = form.severity == s,
                            onClick = { onSeverity(s) },
                            label = { Text(stringResource(severityLabel(s))) },
                            modifier = Modifier.weight(1f).heightIn(min = 56.dp).testTag("severity-$s"),
                        )
                    }
                }
            }

            item {
                Card(colors = CardDefaults.cardColors()) {
                    Row(Modifier.padding(12.dp).fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                        Text(
                            when {
                                form.fix != null -> stringResource(R.string.location_ok, form.fix.accuracyM.toInt())
                                form.locating -> stringResource(R.string.location_searching)
                                else -> stringResource(R.string.location_missing)
                            },
                            modifier = Modifier.weight(1f),
                        )
                        TextButton(onClick = onLocate, enabled = !form.locating) { Text(stringResource(R.string.location_refresh)) }
                    }
                }
            }

            item {
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp), modifier = Modifier.fillMaxWidth()) {
                    if (form.photo == null) {
                        OutlinedButton(onClick = onTakePhoto, modifier = Modifier.weight(1f).heightIn(min = 56.dp)) {
                            Text(stringResource(R.string.add_photo))
                        }
                    } else {
                        OutlinedButton(onClick = onRemovePhoto, modifier = Modifier.weight(1f).heightIn(min = 56.dp)) {
                            Text(stringResource(R.string.photo_added))
                        }
                    }
                    if (form.voice == null) {
                        OutlinedButton(onClick = onToggleVoice, modifier = Modifier.weight(1f).heightIn(min = 56.dp)) {
                            Text(stringResource(if (form.recording) R.string.voice_stop else R.string.voice_record))
                        }
                    } else {
                        OutlinedButton(onClick = onRemoveVoice, modifier = Modifier.weight(1f).heightIn(min = 56.dp)) {
                            Text(stringResource(R.string.voice_added))
                        }
                    }
                }
            }

            item {
                OutlinedTextField(
                    value = form.note,
                    onValueChange = onNote,
                    label = { Text(stringResource(R.string.note_optional)) },
                    modifier = Modifier.fillMaxWidth(),
                    minLines = 2,
                )
            }

            item {
                Button(
                    onClick = onSubmit,
                    enabled = form.canSubmit,
                    modifier = Modifier.fillMaxWidth().heightIn(min = 64.dp).testTag("submit"),
                ) { Text(stringResource(R.string.send_report), style = MaterialTheme.typography.titleLarge) }
                if (form.justSaved) {
                    Text(stringResource(R.string.saved_will_send), style = MaterialTheme.typography.bodyMedium, modifier = Modifier.padding(top = 8.dp))
                }
            }

            if (recent.isNotEmpty()) {
                item { SectionTitle(R.string.my_reports) }
                items(recent, key = { it.id }) { r -> OutboxRow(r) }
            }
            item { Spacer(Modifier.height(24.dp)) }
        }
    }
}

@Composable
private fun SectionTitle(res: Int) {
    Text(stringResource(res), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.SemiBold, modifier = Modifier.padding(top = 8.dp))
}

@Composable
private fun OutboxRow(r: ReportStatus) {
    val hazard = Hazard.entries.firstOrNull { it.wire == r.hazard }
    Card(Modifier.fillMaxWidth().testTag("outbox-${r.state}")) {
        Column(Modifier.padding(12.dp)) {
            Text(hazard?.let { stringResource(hazardLabel(it)) } ?: r.hazard, fontWeight = FontWeight.SemiBold)
            Text(
                when (r.state) {
                    OutboxState.SENT ->
                        if (r.mediaTotal > r.mediaDone) stringResource(R.string.status_sent_media_pending, r.mediaDone, r.mediaTotal)
                        else stringResource(R.string.status_sent)
                    OutboxState.REJECTED -> stringResource(R.string.status_rejected)
                    else -> stringResource(R.string.status_waiting)
                },
                style = MaterialTheme.typography.bodyMedium,
            )
        }
    }
}

private fun hazardLabel(h: Hazard) = when (h) {
    Hazard.ABNORMAL_WAVES -> R.string.hazard_abnormal_waves
    Hazard.COASTAL_FLOODING -> R.string.hazard_coastal_flooding
    Hazard.EROSION -> R.string.hazard_erosion
    Hazard.UNUSUAL_SEA -> R.string.hazard_unusual_sea
    Hazard.OTHER -> R.string.hazard_other
}

private fun severityLabel(s: Int) = when (s) {
    1 -> R.string.severity_1
    2 -> R.string.severity_2
    3 -> R.string.severity_3
    else -> R.string.severity_4
}
