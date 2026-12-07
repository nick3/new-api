package model

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
)

var activeLogRequestPolicy atomic.Pointer[logRequestPolicy]

type logRequestPolicy struct {
	users   map[int]struct{} // nil selects every identified user
	observe *logRequestObservation
}

type observedLogChunk struct {
	userID int
	day    int64
	digest string
}

// Observation keeps only keys, never payloads. Eviction and multiple gateway
// processes can underestimate reuse, so the report includes cache evictions.
type logRequestObservation struct {
	sync.Mutex
	keys   map[observedLogChunk]struct{}
	fifo   []observedLogChunk
	next   int
	last   time.Time
	window logRequestWindow
}

type logRequestWindow struct {
	requests, candidates, newChunks, evictions int64
	inputBytes, projectedBytes                 int64
	encodeTime                                 time.Duration
}

func configureLogRequestDedup() error {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("LOG_REQUEST_DEDUP_MODE")))
	if mode == "" || mode == "off" {
		activeLogRequestPolicy.Store(nil)
		return nil
	}
	policy := &logRequestPolicy{}
	switch mode {
	case "observe":
		policy.observe = &logRequestObservation{keys: make(map[observedLogChunk]struct{}), last: time.Now()}
	case "write":
	default:
		return errors.New("LOG_REQUEST_DEDUP_MODE must be off, observe or write")
	}
	selection := strings.TrimSpace(os.Getenv("LOG_REQUEST_DEDUP_USERS"))
	if selection != "" && selection != "*" {
		policy.users = make(map[int]struct{})
		for part := range strings.SplitSeq(selection, ",") {
			id, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || id <= 0 {
				return errors.New("LOG_REQUEST_DEDUP_USERS must contain positive user IDs or *")
			}
			policy.users[id] = struct{}{}
		}
	}
	activeLogRequestPolicy.Store(policy)
	return nil
}

func planLogRequest(userID int, createdAt int64, body string) (string, map[string]string) {
	policy := activeLogRequestPolicy.Load()
	if policy == nil || userID <= 0 || body == "" {
		return "", nil
	}
	if policy.users != nil {
		if _, ok := policy.users[userID]; !ok {
			return "", nil
		}
	}
	if policy.observe == nil {
		return encodeLogRequest(body)
	}
	start := time.Now()
	manifest, chunks := encodeLogRequest(body)
	policy.observe.record(userID, createdAt/86400, len(body), manifest, chunks, time.Since(start))
	return "", nil
}

func (o *logRequestObservation) record(userID int, day int64, inputBytes int, manifest string, chunks map[string]string, elapsed time.Duration) {
	const maxKeys = 32768
	o.Lock()
	o.window.requests++
	o.window.inputBytes += int64(inputBytes)
	o.window.encodeTime += elapsed
	if manifest == "" {
		o.window.projectedBytes += int64(inputBytes)
	} else {
		o.window.candidates++
		o.window.projectedBytes += int64(len(manifest))
		for digest, body := range chunks {
			key := observedLogChunk{userID: userID, day: day, digest: digest}
			if _, found := o.keys[key]; found {
				continue
			}
			if len(o.fifo) < maxKeys {
				o.fifo = append(o.fifo, key)
			} else {
				delete(o.keys, o.fifo[o.next])
				o.fifo[o.next] = key
				o.next = (o.next + 1) % maxKeys
				o.window.evictions++
			}
			o.keys[key] = struct{}{}
			o.window.newChunks++
			o.window.projectedBytes += int64(len(body))
		}
	}
	now := time.Now()
	if now.Sub(o.last) < time.Minute {
		o.Unlock()
		return
	}
	w := o.window
	o.last, o.window = now, logRequestWindow{}
	o.Unlock()
	common.SysLog(common.LogText("request log dedup observation: requests=%d candidates=%d input_bytes=%d projected_bytes=%d new_chunks=%d evictions=%d encode_ms=%d",
		w.requests, w.candidates, w.inputBytes, w.projectedBytes, w.newChunks, w.evictions, w.encodeTime.Milliseconds()))
}
