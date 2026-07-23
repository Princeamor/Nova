// Command nova-bridge joins a Mumble channel and bridges its audio to an
// ElevenLabs Conversational AI agent, so avatars in that channel can talk to the
// agent ("Nova") by voice.
//
//	avatar voice -> Murmur channel -> nova-bridge -> ElevenLabs (audio in)
//	               Murmur channel <- nova-bridge <- ElevenLabs (audio out)
//
// Mumble audio is 48 kHz mono; ElevenLabs here is 16 kHz mono (agent must be set to
// pcm_16000). We resample 3:1 both ways. No OpenAL; audio flows through gumble's
// AudioListeners (in) and Client.AudioOutgoing (out).
package main

import (
	"bytes"
    "crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"gopkg.in/yaml.v3"
	"layeh.com/gumble/gumble"
	"layeh.com/gumble/gumbleutil"
	_ "layeh.com/gumble/opus" // registers the Opus codec for gumble
)

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

type Config struct {
	Mumble struct {
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		Username string `yaml:"username"`
		Password string `yaml:"password"`
		Channel  string `yaml:"channel"`
	} `yaml:"mumble"`

	ElevenLabs struct {
		APIKeyEnv        string `yaml:"api_key_env"`
		AgentID          string `yaml:"agent_id"`
		SignedURL        bool   `yaml:"signed_url"`
		InputSampleRate  int    `yaml:"input_sample_rate"`
		OutputSampleRate int    `yaml:"output_sample_rate"`
	} `yaml:"elevenlabs"`

	VAD struct {
		EnergyThreshold int `yaml:"energy_threshold"`
	} `yaml:"vad"`

	Web struct {
		Listen  string `yaml:"listen"`
		TLSCert string `yaml:"tls_cert"` // PEM cert (full chain). If set with TLSKey, serve https/wss.
		TLSKey  string `yaml:"tls_key"`  // PEM private key (no passphrase).
	} `yaml:"web"`

	Memory struct {
    Endpoint string `yaml:"endpoint"`
    TokenEnv string `yaml:"token_env"`
} `yaml:"memory"`

apiKey      string
memoryToken string
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, err
	}

	if c.Mumble.Port == 0 {
		c.Mumble.Port = 64738
	}
	if c.Mumble.Username == "" {
		c.Mumble.Username = "Nova"
	}
	if c.ElevenLabs.InputSampleRate == 0 {
		c.ElevenLabs.InputSampleRate = 16000
	}
	if c.ElevenLabs.OutputSampleRate == 0 {
		c.ElevenLabs.OutputSampleRate = 16000
	}
	if c.VAD.EnergyThreshold == 0 {
		c.VAD.EnergyThreshold = 500
	}
	if c.Web.Listen == "" {
		c.Web.Listen = ":6010"
	}

	keyEnv := c.ElevenLabs.APIKeyEnv
	if keyEnv == "" {
		keyEnv = "ELEVENLABS_API_KEY"
	}

	c.apiKey = strings.TrimSpace(os.Getenv(keyEnv))
if c.apiKey == "" {
    return nil, io.EOF
}

if c.Memory.Endpoint != "" {
    tokenEnv := c.Memory.TokenEnv
    if tokenEnv == "" {
        tokenEnv = "NOVA_MEMORY_INGEST_TOKEN"
    }
    c.memoryToken = strings.TrimSpace(os.Getenv(tokenEnv))
    if c.memoryToken == "" {
        return nil, &jsonErr{"Nova memory token not set in " + tokenEnv}
    }
}

return &c, nil
}

// ---------------------------------------------------------------------------
// Resampling (48 kHz <-> 16 kHz, integer 3:1). Good enough for a voice bot.
// ---------------------------------------------------------------------------

func downsample48to16(in []int16) []int16 {
	out := make([]int16, 0, len(in)/3)
	for i := 0; i+2 < len(in); i += 3 {
		v := (int32(in[i]) + int32(in[i+1]) + int32(in[i+2])) / 3
		out = append(out, int16(v))
	}
	return out
}

func upsample16to48(in []int16) []int16 {
	out := make([]int16, 0, len(in)*3)
	for i := 0; i < len(in); i++ {
		a := int32(in[i])
		var b int32
		if i+1 < len(in) {
			b = int32(in[i+1])
		} else {
			b = a
		}
		out = append(out, int16(a))
		out = append(out, int16(a+(b-a)/3))
		out = append(out, int16(a+2*(b-a)/3))
	}
	return out
}

func pcm16ToBytes(s []int16) []byte {
	b := make([]byte, len(s)*2)
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(v))
	}
	return b
}

func bytesToPCM16(b []byte) []int16 {
	n := len(b) / 2
	s := make([]int16, n)
	for i := 0; i < n; i++ {
		s[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return s
}

func rms(s []int16) int {
	if len(s) == 0 {
		return 0
	}
	var sum int64
	for _, v := range s {
		sum += int64(v) * int64(v)
	}
	mean := sum / int64(len(s))

	r := int64(0)
	for r*r <= mean {
		r++
	}
	return int(r - 1)
}

// ---------------------------------------------------------------------------
// ElevenLabs realtime WebSocket client
// ---------------------------------------------------------------------------

const elAPIRoot = "https://api.elevenlabs.io"
const elWSRoot = "wss://api.elevenlabs.io"

type ElevenLabs struct {
	cfg     *Config
	conn    *websocket.Conn
	writeMu sync.Mutex

	onAudio  func([]byte) // agent audio, pcm16 at output rate
	onInterr func()

	onAgentResponse  func(string)
	onUserTranscript func(string)

	chatBuf     string // accumulates streamed agent_chat_response_part text
	lastEmitted string // last agent reply broadcast, to drop exact duplicates
}

// emitAgentText forwards a completed agent reply to the web UI, dropping an exact
// duplicate of the previous one. The agent can emit the same turn twice (a full
// agent_response AND a streamed agent_chat_response_part), which would otherwise
// show up doubled.
func (e *ElevenLabs) emitAgentText(text string) {
	text = strings.TrimSpace(text)
	if text == "" || text == e.lastEmitted {
		return
	}
	e.lastEmitted = text
	log.Printf("Nova: %s", text)
	if e.onAgentResponse != nil {
		e.onAgentResponse(text)
	}
}

func (e *ElevenLabs) signedURL() (string, error) {
	url := elAPIRoot + "/v1/convai/conversation/get_signed_url?agent_id=" + e.cfg.ElevenLabs.AgentID

	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("xi-api-key", e.cfg.apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	var d struct {
		SignedURL string `json:"signed_url"`
	}
	if err := json.Unmarshal(body, &d); err != nil || d.SignedURL == "" {
		return "", &jsonErr{"get_signed_url failed: " + string(body)}
	}

	return d.SignedURL, nil
}

type jsonErr struct{ s string }

func (e *jsonErr) Error() string { return e.s }

func (e *ElevenLabs) connect() error {
	var url string
	var hdr http.Header

	if e.cfg.ElevenLabs.SignedURL {
		u, err := e.signedURL()
		if err != nil {
			return err
		}
		url = u
	} else {
		url = elWSRoot + "/v1/convai/conversation?agent_id=" + e.cfg.ElevenLabs.AgentID
		hdr = http.Header{"xi-api-key": {e.cfg.apiKey}}
	}

	dialer := websocket.DefaultDialer
	dialer.TLSClientConfig = &tls.Config{}

	conn, _, err := dialer.Dial(url, hdr)
	if err != nil {
		return err
	}

	e.conn = conn
	e.send(map[string]any{"type": "conversation_initiation_client_data"})

	log.Printf("ElevenLabs conversation connected (agent=%s)", e.cfg.ElevenLabs.AgentID)
	return nil
}

func (e *ElevenLabs) send(obj map[string]any) {
	if e.conn == nil {
		return
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	_ = e.conn.WriteJSON(obj)
}

func (e *ElevenLabs) sendAudio(pcm16 []byte) {
	if len(pcm16) == 0 {
		return
	}
	e.send(map[string]any{"user_audio_chunk": base64.StdEncoding.EncodeToString(pcm16)})
}

// sendUserMessage injects typed web text into the ElevenLabs conversation.
func (e *ElevenLabs) sendUserMessage(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}

	e.send(map[string]any{
		"type": "user_message",
		"text": text,
	})
}

func (e *ElevenLabs) readLoop() {
	for {
		_, data, err := e.conn.ReadMessage()
		if err != nil {
			log.Printf("ElevenLabs read ended: %v", err)
			return
		}

		var m struct {
			Type       string          `json:"type"`
			AudioEvent json.RawMessage `json:"audio_event"`
			PingEvent  json.RawMessage `json:"ping_event"`
			AgentResp  json.RawMessage `json:"agent_response_event"`
			UserTrans  json.RawMessage `json:"user_transcription_event"`
			ChatPart   json.RawMessage `json:"text_response_part"`
			ErrorEvent json.RawMessage `json:"error_event"`
		}
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}

		switch m.Type {
		case "audio":
			var a struct {
				AudioBase64 string `json:"audio_base_64"`
			}
			_ = json.Unmarshal(m.AudioEvent, &a)
			if a.AudioBase64 != "" && e.onAudio != nil {
				if raw, err := base64.StdEncoding.DecodeString(a.AudioBase64); err == nil {
					e.onAudio(raw)
				}
			}

		case "ping":
			var p struct {
				EventID int64 `json:"event_id"`
			}
			_ = json.Unmarshal(m.PingEvent, &p)
			e.send(map[string]any{"type": "pong", "event_id": p.EventID})

		case "interruption":
			if e.onInterr != nil {
				e.onInterr()
			}

		case "agent_response":
			var a struct {
				AgentResponse string `json:"agent_response"`
			}
			_ = json.Unmarshal(m.AgentResp, &a)
			e.emitAgentText(a.AgentResponse)

		case "agent_chat_response_part":
			// Text/chat-mode agents stream their reply as start/delta/stop
			// parts instead of a single agent_response. Accumulate and emit
			// the full sentence on stop so the web UI shows Nova's reply.
			var p struct {
				Text string `json:"text"`
				Type string `json:"type"` // start | delta | stop
			}
			_ = json.Unmarshal(m.ChatPart, &p)
			switch p.Type {
			case "start":
				e.chatBuf = p.Text
			case "delta":
				e.chatBuf += p.Text
			case "stop":
				e.chatBuf += p.Text
				e.emitAgentText(e.chatBuf)
				e.chatBuf = ""
			}

		case "client_error":
			// Surface server-side rejections that would otherwise be silent
			// (e.g. an unsupported message) so failures are diagnosable.
			var ce struct {
				Code      int    `json:"code"`
				ErrorName string `json:"error_name"`
				Message   string `json:"message"`
			}
			_ = json.Unmarshal(m.ErrorEvent, &ce)
			log.Printf("ElevenLabs client_error: code=%d name=%q message=%q", ce.Code, ce.ErrorName, ce.Message)

		case "user_transcript":
			var u struct {
				UserTranscript string `json:"user_transcript"`
			}
			_ = json.Unmarshal(m.UserTrans, &u)
			if u.UserTranscript != "" {
				log.Printf("user: %s", u.UserTranscript)

				if e.onUserTranscript != nil {
					e.onUserTranscript(u.UserTranscript)
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Bridge
// ---------------------------------------------------------------------------

type Bridge struct {
	cfg    *Config
	client *gumble.Client
	el     *ElevenLabs
	hub    *WebHub

	lastMu      sync.Mutex
	lastSpeaker string

	playMu  sync.Mutex
	playBuf []int16 // 48 kHz samples queued for playback into the channel

	// Mixer: ElevenLabs expects ONE mono stream. Gumble delivers a separate
	// OnAudioStream per talking user, so we buffer each user's 16 kHz samples
	// keyed by session id and let a single mixLoop sum all active speakers into
	// one real-time frame. Without this, two speakers' frames interleave on the
	// one EL socket at 2x real-time and arrive garbled.
	mixMu      sync.Mutex
	mixBuf     map[uint32][]int16 // session id -> pending 16 kHz samples
	mixActive  int                // number of open input streams
	mixRunning bool               // whether mixLoop is running
}

func (b *Bridge) setLastSpeaker(name string) {
	name = strings.TrimSpace(name)
	if name == "" || name == "?" {
		return
	}

	b.lastMu.Lock()
	b.lastSpeaker = name
	b.lastMu.Unlock()
}

func (b *Bridge) getLastSpeaker() string {
	b.lastMu.Lock()
	defer b.lastMu.Unlock()

	if b.lastSpeaker == "" {
		return "User"
	}
	return b.lastSpeaker
}

func (b *Bridge) onUserTranscript(text string) {
    b.storeMemory("user", b.getLastSpeaker(), text)
	if b.hub == nil {
		return
	}

	b.hub.Broadcast(WebMessage{
		Type:    "user_transcript",
		Speaker: b.getLastSpeaker(),
		Text:    text,
	})
}

func (b *Bridge) onAgentResponse(text string) {
    b.storeMemory("assistant", "Nova", text)
	if b.hub == nil {
		return
	}

	b.hub.Broadcast(WebMessage{
		Type:    "agent_response",
		Speaker: "Nova",
		Text:    text,
	})
}

// storeMemory writes completed transcripts to Vercel without interrupting audio.
func (b *Bridge) storeMemory(role, speaker, text string) {
    if b.cfg.Memory.Endpoint == "" || b.cfg.memoryToken == "" {
        return
    }

   payload, err := json.Marshal(map[string]any{
    "room": b.cfg.Mumble.Channel,
    "messages": []map[string]string{{
        "role":       role,
        "speaker":    speaker,
        "content":    strings.TrimSpace(text),
        "occurredAt": time.Now().UTC().Format(time.RFC3339Nano),
    }},
})
    if err != nil {
        log.Printf("Nova memory encode failed: %v", err)
        return
    }

    go func() {
        req, err := http.NewRequest(http.MethodPost, b.cfg.Memory.Endpoint, bytes.NewReader(payload))
        if err != nil {
            log.Printf("Nova memory request failed: %v", err)
            return
        }
        req.Header.Set("Authorization", "Bearer "+b.cfg.memoryToken)
        req.Header.Set("Content-Type", "application/json")

        client := &http.Client{Timeout: 10 * time.Second}
        resp, err := client.Do(req)
        if err != nil {
            log.Printf("Nova memory ingest failed: %v", err)
            return
        }
        defer resp.Body.Close()

        if resp.StatusCode < 200 || resp.StatusCode >= 300 {
            body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
            log.Printf("Nova memory ingest rejected: status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(body)))
            return
        }

        log.Printf("Nova memory saved: role=%s speaker=%q", role, speaker)
    }()
}

const mixFrame = 320 // 20 ms @ 16 kHz

// OnAudioStream (gumble.AudioListener) - incoming channel audio from a user.
// Each user's audio is downsampled and queued per session; mixLoop combines
// them into a single mono stream for ElevenLabs.
func (b *Bridge) OnAudioStream(e *gumble.AudioStreamEvent) {
	var session uint32
	name := "?"

	if e.User != nil {
		name = e.User.Name
		session = e.User.Session
	}

	b.setLastSpeaker(name)
	log.Printf("incoming audio stream from user %q (session %d)", name, session)

	b.mixMu.Lock()
	if b.mixBuf == nil {
		b.mixBuf = make(map[uint32][]int16)
	}
	b.mixActive++
	if !b.mixRunning {
		b.mixRunning = true
		go b.mixLoop()
	}
	b.mixMu.Unlock()

	go func() {
		for pkt := range e.C {
			down := downsample48to16(pkt.AudioBuffer)

			b.mixMu.Lock()
			b.mixBuf[session] = append(b.mixBuf[session], down...)
			b.mixMu.Unlock()
		}

		b.mixMu.Lock()
		b.mixActive--
		b.mixMu.Unlock()
	}()
}

// mixLoop sums all active speakers into one 20 ms mono frame every 20 ms and
// sends it to ElevenLabs at real time. It streams silence between/after speech
// so EL's server-side turn detection sees the trailing silence and ends turns.
func (b *Bridge) mixLoop() {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	var silentTail, sent int
	var lastLog time.Time

	for range ticker.C {
		mix := make([]int32, mixFrame)
		any := false

		b.mixMu.Lock()
		for session, buf := range b.mixBuf {
			n := len(buf)
			if n == 0 {
				continue
			}
			if n > mixFrame {
				n = mixFrame
			}

			for i := 0; i < n; i++ {
				mix[i] += int32(buf[i])
			}

			if buf = buf[n:]; len(buf) == 0 {
				delete(b.mixBuf, session)
			} else {
				b.mixBuf[session] = buf
			}

			any = true
		}

		if b.mixActive == 0 && !any {
			if silentTail++; silentTail > 25 { // about 500 ms
				b.mixRunning = false
				b.mixMu.Unlock()
				log.Printf("mixLoop idle; stopped")
				return
			}
		} else {
			silentTail = 0
		}
		b.mixMu.Unlock()

		frame := make([]int16, mixFrame)
		for i, v := range mix {
			if v > 32767 {
				v = 32767
			} else if v < -32768 {
				v = -32768
			}
			frame[i] = int16(v)
		}

		b.el.sendAudio(pcm16ToBytes(frame))
		sent++

		if time.Since(lastLog) >= 2*time.Second {
			log.Printf("mixLoop: sent=%d frames (mixed)", sent)
			sent = 0
			lastLog = time.Now()
		}
	}
}

// onAgentAudio - ElevenLabs audio to play into the channel, pcm16 at output rate.
func (b *Bridge) onAgentAudio(raw []byte) {
	pcm := bytesToPCM16(raw)
	up := upsample16to48(pcm) // 16 kHz -> 48 kHz

	b.playMu.Lock()
	b.playBuf = append(b.playBuf, up...)
	b.playMu.Unlock()
}

func (b *Bridge) onInterruption() {
	b.playMu.Lock()
	b.playBuf = b.playBuf[:0]
	b.playMu.Unlock()
}

// playbackLoop paces 10 ms, 480-sample @48k frames into the channel.
func (b *Bridge) playbackLoop() {
	out := b.client.AudioOutgoing()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for range ticker.C {
		b.playMu.Lock()
		if len(b.playBuf) >= 480 {
			frame := make(gumble.AudioBuffer, 480)
			for i := 0; i < 480; i++ {
				frame[i] = b.playBuf[i]
			}
			b.playBuf = b.playBuf[480:]
			b.playMu.Unlock()

			out <- frame
		} else {
			b.playMu.Unlock()
		}
	}
}

func (b *Bridge) tryJoin() {
	if b.client == nil || b.cfg.Mumble.Channel == "" {
		return
	}

	leaf := b.cfg.Mumble.Channel
	if i := strings.LastIndex(leaf, "/"); i >= 0 {
		leaf = leaf[i+1:]
	}

	root := b.client.Channels[0]
	if root == nil {
		return
	}

	if target := root.Find(leaf); target != nil {
		if b.client.Self != nil && b.client.Self.Channel != target {
			b.client.Self.Move(target)
			log.Printf("joined channel %q", leaf)
		}
		return
	}

	log.Printf("channel %q not found; staying in Root (shared) so voice flows", leaf)
}

func (b *Bridge) run() error {
	// ElevenLabs
	b.el = &ElevenLabs{
		cfg:              b.cfg,
		onAudio:          b.onAgentAudio,
		onInterr:         b.onInterruption,
		onAgentResponse:  b.onAgentResponse,
		onUserTranscript: b.onUserTranscript,
	}

	if err := b.el.connect(); err != nil {
		return err
	}

	go b.el.readLoop()
	go b.startWebUI()

	// Mumble
	config := gumble.NewConfig()
	config.Username = b.cfg.Mumble.Username
	config.Password = b.cfg.Mumble.Password
	config.AudioListeners.Attach(b)
	config.Attach(gumbleutil.Listener{
		Connect: func(e *gumble.ConnectEvent) {
			// The Connect event fires during DialWithDialer, before the outer
			// b.client = client assignment runs, so populate it here.
			b.client = e.Client
			log.Printf("Mumble connected")
			b.tryJoin()
			go b.playbackLoop()
		},
		ChannelChange: func(e *gumble.ChannelChangeEvent) {
			b.tryJoin()
		},
		Disconnect: func(e *gumble.DisconnectEvent) {
			log.Printf("Mumble disconnected: %s", e.String)
		},
	})

	tlsCfg := &tls.Config{InsecureSkipVerify: true} // Murmur self-signed
	addr := b.cfg.Mumble.Host + ":" + itoa(b.cfg.Mumble.Port)

	log.Printf("dialing Murmur at %s (user=%q)", addr, config.Username)

	client, err := gumble.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, addr, config, tlsCfg)
	if err != nil {
		return err
	}

	b.client = client
	select {}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}

	neg := n < 0
	if neg {
		n = -n
	}

	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}

	if neg {
		i--
		buf[i] = '-'
	}

	return string(buf[i:])
}

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config.yaml")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		if err == io.EOF {
			log.Fatalf("ElevenLabs API key not set. Put it in the env var named by elevenlabs.api_key_env, default ELEVENLABS_API_KEY.")
		}
		log.Fatalf("config: %v", err)
	}

	b := &Bridge{cfg: cfg}
	if err := b.run(); err != nil {
		log.Fatalf("bridge: %v", err)
	}
}
