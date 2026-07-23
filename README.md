# Nova Bridge — Mumble ↔ ElevenLabs voice agent

Joins a Mumble/Murmur channel and bridges its audio to an **ElevenLabs Conversational AI**
agent ("Nova"), so avatars in that channel talk to the agent **by voice**.

```
 avatar voice ─► Murmur channel "Maze CLUB" ─► nova-bridge ─► ElevenLabs (audio in)
                 Murmur channel "Maze CLUB" ◄─ nova-bridge ◄─ ElevenLabs (audio out)
```

- Runs on the **maze.bz machine** (reaches Murmur on `127.0.0.1:64738`).
- Uses `gumble` for Mumble audio (Opus via `layeh.com/gumble/opus`, statically linked through
  gopus). **No OpenAL** — audio flows through gumble's `AudioListeners` (in) and
  `AudioOutgoing` (out). Resamples 48 kHz ↔ 16 kHz (3:1) both ways.

## Prerequisites

- The ElevenLabs agent must be configured for **PCM 16 kHz** input *and* output (`pcm_16000`).
- Build toolchain: Go + a C compiler (MinGW-w64 gcc). **No libopus/OpenAL install needed** —
  gopus vendors and statically compiles Opus.

## Configure

```powershell
Copy-Item config.example.yaml config.yaml
$env:ELEVENLABS_API_KEY = "sk_..."   # do NOT commit the key
```
Edit `config.yaml`: set `mumble.channel` to the **region name** (viewer joins a channel named
after the region — Maze CLUB), and `elevenlabs.agent_id`.

## Build & run (Windows)

```powershell
.\build-windows.ps1        # builds nova-bridge.exe
.\nova-bridge.exe --config config.yaml
```

You should see `dialing Murmur…`, `Mumble connected`, `joined channel "Maze CLUB"`, and
`ElevenLabs conversation connected`. In a Mumble desktop client you'll see a **Nova** user in
the channel. Talk from the viewer (with `VoiceBackendOverride=mumble`, in the Maze CLUB region)
and Nova should respond by voice.

## How the channel works

The viewer's helper joins a Mumble channel named after the **region** (we set
`spatialChannelName()` to the region name). Nova joins the same channel name, so everyone in the
region shares one channel with Nova. Nova creates the channel (temporary) if it doesn't exist yet.

## Notes / limits

- ElevenLabs is **turn-based** — with one speaker it's clean; a crowd all talking causes
  crosstalk (floor control is a later problem).
- Barge-in: on ElevenLabs `interruption`, queued agent audio is dropped.
- Rotate your API key if it was ever pasted somewhere public.
