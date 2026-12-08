// Package delivery implements buffered HTTP response coding for Dram.
package delivery

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"runtime"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// SelectCoding matches Accept-Encoding field values against the available
// non-identity codings in server preference order. It returns the chosen
// coding, "identity", or "" if no representation is acceptable.
// Identity is a fallback unless explicitly weighted. When identity and a
// coding have the same weight, prefer the coding. For repeated offers of the
// same name, use the highest weight.
func SelectCoding(values []string, codings []string) string {
	weights := make(map[string]int, len(codings)+2)
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(item, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "" {
				continue
			}
			weight := codingWeight(params)
			if previous, ok := weights[name]; !ok || weight > previous {
				weights[name] = weight
			}
		}
	}

	wildcard, hasWildcard := weights["*"]
	best := ""
	bestWeight := 0
	for _, coding := range codings {
		weight, offered := weights[coding]
		if !offered {
			weight = wildcard
		}
		if weight > bestWeight {
			best = coding
			bestWeight = weight
		}
	}
	if identity, explicit := weights["identity"]; explicit {
		if identity > bestWeight {
			return "identity"
		}
		return best
	}
	if best != "" || (hasWildcard && wildcard == 0) {
		return best
	}
	return "identity"
}

func codingWeight(params string) int {
	weight := 1000
	seen := false
	for param := range strings.SplitSeq(params, ";") {
		key, value, ok := strings.Cut(param, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		if !ok || seen {
			return 0
		}
		seen = true
		weight = parseWeight(strings.TrimSpace(value))
	}
	return weight
}

// parseWeight uses thousandths so equivalent weights tie exactly. In addition
// to standard qvalues, accept the common shorthand .5 for 0.5.
func parseWeight(value string) int {
	whole, fraction, hasDot := strings.Cut(value, ".")
	if whole == "" && hasDot && fraction != "" {
		whole = "0"
	}
	if (whole != "0" && whole != "1") || len(fraction) > 3 {
		return 0
	}
	weight := 0
	factor := 100
	for i := range len(fraction) {
		digit := fraction[i]
		if digit < '0' || digit > '9' {
			return 0
		}
		weight += int(digit-'0') * factor
		factor /= 10
	}
	if whole == "1" {
		if weight != 0 {
			return 0
		}
		return 1000
	}
	return weight
}

// Limit process-wide encoder work and scratch memory, including cache misses
// from different apps.
var encodeSlots = make(chan struct{}, min(4, runtime.GOMAXPROCS(0)))

// Encode returns body encoded with coding. A writer failure or an unknown
// coding is unexpected and panics instead of returning a partial body.
func Encode(coding string, body []byte) []byte {
	return encode(coding, body, false)
}

// EncodeNegotiated reuses gzip writers only on the opt-in negotiation path.
func EncodeNegotiated(coding string, body []byte) []byte {
	return encode(coding, body, true)
}

func encode(coding string, body []byte, reuseGzip bool) []byte {
	if coding == "identity" {
		return body
	}
	encodeSlots <- struct{}{}
	defer func() { <-encodeSlots }()

	if coding == "gzip" && reuseGzip {
		return encodeGzip(body)
	}

	var buffer bytes.Buffer
	var writer io.WriteCloser
	switch coding {
	case "gzip":
		// Keep the same deterministic stream as Dram's prior gzip::NewWriter.
		writer = gzip.NewWriter(&buffer)
	case "br":
		writer = brotli.NewWriter(&buffer)
	case "zstd":
		// Keep the process-wide limit meaningful: each writer uses one worker.
		encoder, err := zstd.NewWriter(&buffer, zstd.WithEncoderConcurrency(1), zstd.WithZeroFrames(true))
		if err != nil {
			panic(err)
		}
		writer = encoder
	default:
		panic(fmt.Sprintf("unsupported content coding %q", coding))
	}
	writeAndClose(writer, body)
	return buffer.Bytes()
}

func writeAndClose(writer io.WriteCloser, body []byte) {
	if _, err := writer.Write(body); err != nil {
		panic(err)
	}
	if err := writer.Close(); err != nil {
		panic(err)
	}
}

// Use at most one writer per encoder slot and allocate them lazily. The
// writer targets a stable sink, so an idle writer never retains a response
// buffer (including when gzip's internal flate writer holds the sink).
var gzipWriters = make(chan *gzipEncoder, cap(encodeSlots))

type gzipEncoder struct {
	writer *gzip.Writer
	dest   io.Writer
}

func (e *gzipEncoder) Write(data []byte) (int, error) { return e.dest.Write(data) }

// The caller holds an encoder slot. An unsuccessful encode isn't recycled.
func encodeGzip(body []byte) []byte {
	var encoder *gzipEncoder
	select {
	case encoder = <-gzipWriters:
		encoder.writer.Reset(encoder)
	default:
		encoder = &gzipEncoder{}
		encoder.writer = gzip.NewWriter(encoder)
	}
	var buffer bytes.Buffer
	encoder.dest = &buffer
	writeAndClose(encoder.writer, body)
	encoder.dest = nil
	gzipWriters <- encoder
	return buffer.Bytes()
}

// MatchesIfNoneMatch reports whether a field value weakly matches the entity
// tag of an existing representation. A lone wildcard needs no entity tag.
func MatchesIfNoneMatch(values []string, etag string) bool {
	etag = strings.Trim(etag, " \t")
	wanted, tail := scanEntityTag(etag)
	if tail != "" {
		wanted = ""
	}
	for _, value := range values {
		value = strings.Trim(value, " \t")
		if value == "*" {
			return true
		}
		if wanted != "" && matchesEntityTagList(value, wanted) {
			return true
		}
	}
	return false
}

func matchesEntityTagList(value, wanted string) bool {
	matched := false
	for value != "" {
		if value[0] == ',' { // Ignore empty list elements.
			value = strings.TrimLeft(value[1:], " \t")
			continue
		}
		tag, tail := scanEntityTag(value)
		if tag == "" {
			return false
		}
		matched = matched || tag == wanted
		value = strings.TrimLeft(tail, " \t")
		if value != "" && value[0] != ',' {
			return false
		}
	}
	return matched
}

// scanEntityTag reads one RFC 9110 entity-tag, returning its quoted opaque
// tag (without the weakness indicator) and the unconsumed input. Commas and
// backslashes in an opaque tag are literal, not separators or escapes.
func scanEntityTag(value string) (string, string) {
	value = strings.TrimPrefix(value, "W/")
	if len(value) < 2 || value[0] != '"' {
		return "", ""
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '"':
			return value[:i+1], value[i+1:]
		case c == 0x21 || c >= 0x23 && c <= 0x7e || c >= 0x80:
		default:
			return "", ""
		}
	}
	return "", ""
}

// RepresentationETag returns a strong validator for the wire body and coding.
// Callers must pass the final encoded bytes for non-identity representations.
func RepresentationETag(coding string, body []byte) string {
	digest := sha256.New()
	digest.Write([]byte(coding))
	digest.Write([]byte{0})
	digest.Write(body)
	return `"` + hex.EncodeToString(digest.Sum(nil)) + `"`
}
