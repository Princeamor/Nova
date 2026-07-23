$path = ".\main.go"
Copy-Item $path "$path.bak"

$s = Get-Content $path -Raw

$s = $s.Replace(
'    "crypto/tls"',
'    "bytes"
    "crypto/tls"'
)

$s = $s.Replace(
'    } `yaml:"web"`

    apiKey string',
'    } `yaml:"web"`

    Memory struct {
        Endpoint string `yaml:"endpoint"`
        TokenEnv string `yaml:"token_env"`
    } `yaml:"memory"`

    apiKey string
    memoryToken string'
)

$s = $s.Replace(
'    return &c, nil
}',
'    if c.Memory.Endpoint != "" {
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
}'
)

$s = $s.Replace(
'func (b *Bridge) onUserTranscript(text string) {',
'func (b *Bridge) onUserTranscript(text string) {
    b.storeMemory("user", b.getLastSpeaker(), text)'
)

$s = $s.Replace(
'func (b *Bridge) onAgentResponse(text string) {',
'func (b *Bridge) onAgentResponse(text string) {
    b.storeMemory("assistant", "Nova", text)'
)

$anchor = @'
const mixFrame = 320 // 20 ms @ 16 kHz
'@

$function = @'
// storeMemory writes completed transcripts to Vercel without interrupting audio.
func (b *Bridge) storeMemory(role, speaker, text string) {
    if b.cfg.Memory.Endpoint == "" || b.cfg.memoryToken == "" {
        return
    }

    payload, err := json.Marshal(map[string]string{
        "role":       role,
        "speaker":    speaker,
        "text":       strings.TrimSpace(text),
        "occurredAt": time.Now().UTC().Format(time.RFC3339Nano),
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
'@

$s = $s.Replace($anchor, $function)
Set-Content -Path $path -Value $s -NoNewline

go build -o nova-bridge.exe .