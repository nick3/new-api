package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/tidwall/gjson"
)

const (
	minLogChunkBytes    = 4 << 10
	maxLogChunkBytes    = 256 << 10
	maxLogLiteralBytes  = 128 << 10
	maxLogManifestBytes = 1 << 20
	maxLogRequestBytes  = 128 << 20
	maxLogChunkRefs     = 8192
)

// Literals[i] precedes the chunk named by Keys[i]. The final literal
// preserves everything after the last chunk, including trailing whitespace.
type logRequestManifest struct {
	Version  int      `json:"v"`
	Size     int      `json:"n"`
	Digest   string   `json:"sha256"`
	Keys     []string `json:"keys"`
	Literals []string `json:"literals"`
}

func logRequestDigest(raw string) string {
	sum := sha256.Sum256(kitutil.StringToByteSlice(raw))
	return hex.EncodeToString(sum[:])
}

func encodeLogRequest(body string) (string, map[string]string) {
	if len(body) < 2*minLogChunkBytes || len(body) > maxLogRequestBytes || !utf8.ValidString(body) ||
		!kitutil.Valid(kitutil.StringToByteSlice(body)) {
		return "", nil
	}
	root := gjson.Parse(body)
	if !root.IsObject() {
		return "", nil
	}

	m := logRequestManifest{Version: 1, Size: len(body)}
	chunks := make(map[string]string)
	cursor, literalBytes := 0, 0
	addRange := func(start, end int) bool {
		literalBytes += start - cursor
		if literalBytes > maxLogLiteralBytes {
			return false
		}
		for start < end {
			if len(m.Keys) >= maxLogChunkRefs {
				return false
			}
			stop := min(start+maxLogChunkBytes, end)
			for stop < end && !utf8.RuneStart(body[stop]) {
				stop--
			}
			raw := body[start:stop]
			key := logRequestDigest(raw)
			chunks[key] = raw
			m.Literals = append(m.Literals, body[cursor:start])
			m.Keys = append(m.Keys, key)
			start, cursor = stop, stop
		}
		return true
	}

	ok := true
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "messages", "contents", "tools":
			if !value.IsArray() {
				return true
			}
		case "input", "system":
			if !value.IsArray() && value.Type != gjson.String {
				return true
			}
		case "instructions":
			if value.Type != gjson.String {
				return true
			}
		case "systemInstruction", "system_instruction":
			if !value.IsObject() {
				return true
			}
		default:
			return true
		}

		if !value.IsArray() {
			if len(value.Raw) >= minLogChunkBytes {
				ok = addRange(value.Index, value.Index+len(value.Raw))
			}
			return ok
		}

		// Group short items from the beginning of the array so appending a
		// turn keeps completed groups stable. Long items stand alone and
		// can be shared even when a client reorders the conversation.
		groupStart := -1
		value.ForEach(func(_, item gjson.Result) bool {
			if !item.IsObject() {
				ok = false
				return false
			}
			end := item.Index + len(item.Raw)
			if groupStart < 0 || len(item.Raw) >= minLogChunkBytes {
				groupStart = item.Index
			}
			if end-groupStart >= minLogChunkBytes {
				ok = addRange(groupStart, end)
				groupStart = -1
			}
			return ok
		})
		return ok
	})
	if !ok || len(m.Keys) == 0 || literalBytes+len(body)-cursor > maxLogLiteralBytes {
		return "", nil
	}

	m.Literals = append(m.Literals, body[cursor:])
	m.Digest = logRequestDigest(body)
	encoded, err := common.Marshal(m)
	if err != nil || len(encoded) > maxLogManifestBytes || len(encoded) >= len(body) {
		return "", nil
	}
	return string(encoded), chunks
}

func validLogRequestDigest(key string) bool {
	return len(key) == sha256.Size*2 && strings.Trim(key, "0123456789abcdef") == ""
}

func parseLogRequestManifest(raw string) (*logRequestManifest, error) {
	var m logRequestManifest
	if len(raw) > maxLogManifestBytes || common.UnmarshalJsonStr(raw, &m) != nil ||
		m.Version != 1 || !validLogRequestDigest(m.Digest) || m.Size <= 0 || m.Size > maxLogRequestBytes ||
		len(m.Keys) == 0 || len(m.Keys) > maxLogChunkRefs || len(m.Literals) != len(m.Keys)+1 {
		return nil, errors.New("invalid request log manifest")
	}
	for _, key := range m.Keys {
		if !validLogRequestDigest(key) {
			return nil, errors.New("invalid request log digest")
		}
	}
	return &m, nil
}

func logRequestChunkKeys(manifest string) ([]string, error) {
	m, err := parseLogRequestManifest(manifest)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(m.Keys))
	seen := make(map[string]bool, len(m.Keys))
	for _, key := range m.Keys {
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	return keys, nil
}

func decodeLogRequest(manifest string, chunks map[string]string) (string, error) {
	m, err := parseLogRequestManifest(manifest)
	if err != nil {
		return "", err
	}
	size := len(m.Literals[len(m.Keys)])
	checked := make(map[string]bool, len(chunks))
	for i, key := range m.Keys {
		chunk := chunks[key]
		if len(chunk) == 0 || len(chunk) > maxLogChunkBytes {
			return "", errors.New("missing or invalid request log chunk")
		}
		if !checked[key] {
			if logRequestDigest(chunk) != key {
				return "", errors.New("request log chunk checksum mismatch")
			}
			checked[key] = true
		}
		size += len(m.Literals[i]) + len(chunk)
		if size > m.Size {
			return "", errors.New("request log length mismatch")
		}
	}
	if size != m.Size {
		return "", errors.New("request log length mismatch")
	}

	var body strings.Builder
	body.Grow(size)
	for i, key := range m.Keys {
		body.WriteString(m.Literals[i])
		body.WriteString(chunks[key])
	}
	body.WriteString(m.Literals[len(m.Keys)])
	if logRequestDigest(body.String()) != m.Digest {
		return "", errors.New("request log checksum mismatch")
	}
	return body.String(), nil
}
