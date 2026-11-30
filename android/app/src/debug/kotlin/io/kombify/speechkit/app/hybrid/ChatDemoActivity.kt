package io.kombify.speechkit.app.hybrid

import android.os.Bundle
import android.text.InputType
import android.view.Gravity
import android.view.inputmethod.EditorInfo
import android.widget.EditText
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material3.FilledIconButton
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.mutableStateListOf
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView

/**
 * Development builds only: a plain messenger-style editor host for recording the installed
 * SpeechKit keyboard in a chat context. It sends nothing anywhere; "Send" only appends the
 * composed text to the local list. Every AI result comes from the keyboard itself.
 */
class ChatDemoActivity : ComponentActivity() {
    private data class Message(val author: String?, val text: String)

    override fun onCreate(savedInstanceState: Bundle?) {
        enableEdgeToEdge()
        super.onCreate(savedInstanceState)
        setContent {
            MaterialTheme(colorScheme = lightColorScheme(primary = Color(0xFF1F5EFF))) {
                val messages = remember {
                    mutableStateListOf(
                        Message("Mia", "Morning! Are we still on track for the beta this week?"),
                        Message("Jonas", "Offline sync is the last open bug. Can you post the plan for the team?"),
                    )
                }
                val list = rememberLazyListState()
                LaunchedEffect(messages.size) { list.animateScrollToItem(messages.size - 1) }
                Surface(Modifier.fillMaxSize(), color = Color(0xFFF3F5F9)) {
                    Column(Modifier.fillMaxSize().imePadding()) {
                        Row(
                            Modifier.fillMaxWidth().background(Color.White).statusBarsPadding()
                                .padding(horizontal = 16.dp, vertical = 12.dp),
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Box(Modifier.size(40.dp).clip(CircleShape).background(Color(0xFF1F5EFF)), Alignment.Center) {
                                Text("LC", color = Color.White, fontWeight = FontWeight.Bold)
                            }
                            Spacer(Modifier.size(12.dp))
                            Column {
                                Text("Launch crew", fontWeight = FontWeight.SemiBold, fontSize = 18.sp)
                                Text("Mia, Jonas, you", color = Color(0xFF6B7280), fontSize = 13.sp)
                            }
                        }
                        LazyColumn(
                            Modifier.weight(1f).fillMaxWidth(), state = list,
                            verticalArrangement = Arrangement.spacedBy(8.dp),
                            contentPadding = androidx.compose.foundation.layout.PaddingValues(12.dp),
                        ) {
                            items(messages) { message -> Bubble(message) }
                        }
                        Row(
                            Modifier.fillMaxWidth().background(Color.White).navigationBarsPadding()
                                .padding(horizontal = 10.dp, vertical = 8.dp),
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            val holder = remember { arrayOfNulls<EditText>(1) }
                            AndroidView(
                                factory = { context ->
                                    EditText(context).apply {
                                        hint = "Message"
                                        inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_MULTI_LINE or
                                            InputType.TYPE_TEXT_FLAG_CAP_SENTENCES
                                        imeOptions = EditorInfo.IME_FLAG_NO_ENTER_ACTION
                                        maxLines = 6
                                        gravity = Gravity.CENTER_VERTICAL
                                        setBackgroundResource(android.R.color.transparent)
                                        setPadding(36, 24, 36, 24)
                                        textSize = 17f
                                        contentDescription = "Message"
                                        holder[0] = this
                                    }
                                },
                                modifier = Modifier.weight(1f).clip(RoundedCornerShape(24.dp)).background(Color(0xFFEDEFF4)),
                            )
                            Spacer(Modifier.size(8.dp))
                            FilledIconButton(onClick = {
                                val field = holder[0] ?: return@FilledIconButton
                                val text = field.text.toString().trim()
                                if (text.isNotEmpty()) { messages.add(Message(null, text)); field.setText("") }
                            }) { Icon(Icons.AutoMirrored.Filled.Send, contentDescription = "Send") }
                        }
                    }
                }
            }
        }
    }

    @androidx.compose.runtime.Composable
    private fun Bubble(message: Message) {
        val mine = message.author == null
        Row(Modifier.fillMaxWidth(), horizontalArrangement = if (mine) Arrangement.End else Arrangement.Start) {
            Column(
                Modifier.widthIn(max = 300.dp)
                    .clip(RoundedCornerShape(18.dp))
                    .background(if (mine) Color(0xFF1F5EFF) else Color.White)
                    .padding(horizontal = 14.dp, vertical = 10.dp),
            ) {
                message.author?.let { Text(it, color = Color(0xFF1F5EFF), fontWeight = FontWeight.SemiBold, fontSize = 13.sp) }
                Text(message.text, color = if (mine) Color.White else Color(0xFF111827), fontSize = 16.sp)
            }
        }
    }
}
