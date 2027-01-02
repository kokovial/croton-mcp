package config

import (
	"encoding/base64"
	"errors"
	"io"
	"path/filepath"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/strictjson"
)

// maxConfigBytes bounds the configuration file read. Larger files fail closed.
const maxConfigBytes = 64 * 1024

// Errors are static so that no file content or partial parse detail can leak
// into diagnostics.
var (
	ErrConfigUnreadable = errors.New("configuration file is unreadable")
	ErrConfigInvalid    = errors.New("configuration file is invalid")
)

// Load reads one absolute-path JSON configuration file into an untrusted
// bridge.Config. Validation and clamping remain the bridge's responsibility.
func Load(path string) (bridge.Config, error) {
	var loaded bridge.Config
	if err := load(path, &loaded); err != nil {
		return bridge.Config{}, err
	}

	return loaded, nil
}

// hookKeyBytes is the decoded length of a webhook signing key.
const hookKeyBytes = 32

// Hook is the owner's signed webhook: the loopback port of its receiver and
// the key that signs events.
type Hook struct {
	Port int
	Key  []byte
}

// LoadHook reads one absolute-path JSON webhook file. It names only a port and
// a key, so no file can send events to another host or path.
func LoadHook(path string) (Hook, error) {
	var file struct {
		Port int    `json:"port"`
		Key  string `json:"key"`
	}
	if err := load(path, &file); err != nil {
		return Hook{}, err
	}

	// Decoding skips line breaks and ignores stray trailing bits, so only a
	// key that encodes back to the same text is canonical.
	key, err := base64.StdEncoding.DecodeString(file.Key)
	if err != nil || len(key) != hookKeyBytes || base64.StdEncoding.EncodeToString(key) != file.Key ||
		file.Port < 1024 || file.Port > 65535 {
		return Hook{}, ErrConfigInvalid
	}

	return Hook{Port: file.Port, Key: key}, nil
}

// load applies Croton's platform-specific secure-file policy before strictly
// decoding one JSON object into target. Configuration schemas share this path
// so no server can bypass the descriptor-relative, no-follow loader.
func load(path string, target any) error {
	if !filepath.IsAbs(path) {
		return ErrConfigUnreadable
	}

	file, err := openSecure(path)
	if err != nil {
		return ErrConfigUnreadable
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !ownedByCurrentUser(info) ||
		info.Size() > maxConfigBytes || info.Mode().Perm()&0o077 != 0 {
		return ErrConfigUnreadable
	}

	contents, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
	if err != nil || len(contents) > maxConfigBytes {
		return ErrConfigUnreadable
	}

	if !strictjson.DecodeObject(contents, maxConfigBytes, target) {
		return ErrConfigInvalid
	}

	return nil
}
