package gpu

import "encoding/json"

// Level is a log severity (matches the host ABI).
type Level int32

const (
	LevelDebug Level = 0
	LevelInfo  Level = 1
	LevelWarn  Level = 2
	LevelError Level = 3
)

// Log records a structured event in the host's run log (a gzip'd JSON-lines file).
// fields may be nil; it is sent as a JSON object. Messages over 8 KiB are truncated and
// fields over 64 KiB are dropped by the host. Log never fails the guest: a fields map that
// cannot be marshalled is replaced by a note.
func Log(level Level, msg string, fields map[string]any) {
	var fb []byte
	if len(fields) > 0 {
		var err error
		if fb, err = json.Marshal(fields); err != nil {
			fb = []byte(`{"_marshal_error":true}`)
		}
	}
	mb := []byte(msg)
	logImport(int32(level), ptrOf(mb), uint32(len(mb)), ptrOf(fb), uint32(len(fb)))
}

// Heartbeat reports progress (step of total; total 0 if unknown). It is cheap: call it
// as often as is convenient. The host records the latest value in every host heartbeat
// and writes a guest_heartbeat event at most once per second.
func Heartbeat(step, total int64) { heartbeatImport(step, total) }
