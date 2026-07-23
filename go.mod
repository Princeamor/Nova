module aperture/nova-bridge

go 1.21

// Nova bridge: Mumble channel <-> ElevenLabs Conversational AI (audio).
// Uses gumble for Mumble audio (Opus via layeh.com/gumble/opus, statically linked
// through gopus - needs cgo + a C compiler, but NO OpenAL). WebSocket via gorilla.
require (
	github.com/gorilla/websocket v1.5.1
	gopkg.in/yaml.v3 v3.0.1
	layeh.com/gumble v0.0.0-20221205141517-d1df60a3cc14
)

require (
	github.com/golang/protobuf v1.3.1 // indirect
	golang.org/x/net v0.17.0 // indirect
	layeh.com/gopus v0.0.0-20161224163843-0ebf989153aa // indirect
)
