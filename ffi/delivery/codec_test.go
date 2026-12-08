package delivery

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"regexp"
	"sync"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func TestSelectCoding(t *testing.T) {
	brFirst := []string{"br", "gzip"}
	gzipFirst := []string{"gzip", "br"}
	gzipOnly := []string{"gzip"}
	for _, tt := range []struct {
		name    string
		values  []string
		codings []string
		want    string
	}{
		{"absent", nil, brFirst, "identity"},
		{"empty", []string{"", " , \t,"}, brFirst, "identity"},
		{"unsupported coding", []string{"zstd"}, brFirst, "identity"},
		{"zstd weighted winner", []string{"br;q=0.8, zstd;q=0.9, gzip;q=0.6"}, []string{"br", "zstd", "gzip"}, "zstd"},
		{"zstd wildcard tiebreak", []string{"*;q=0.3"}, []string{"zstd", "br", "gzip"}, "zstd"},
		{"explicit identity", []string{"identity"}, brFirst, "identity"},
		{"case and optional whitespace", []string{" GZIP ; Q = 0.3 ,\tBr; q = 0.8 "}, brFirst, "br"},
		{"weighted multiple fields", []string{"br;q=0.4", "gzip;q=0.9"}, brFirst, "gzip"},
		{"brotli tie preference", []string{"gzip, br"}, brFirst, "br"},
		{"gzip tie preference", []string{"br, gzip;q=1.000"}, gzipFirst, "gzip"},
		{"wildcard tie preference", []string{"*"}, brFirst, "br"},
		{"wildcard tie with explicit", []string{"gzip;q=0.200, *;q=.2"}, brFirst, "br"},
		{"explicit q=0 beats wildcard", []string{"*;q=1, br;q=0"}, brFirst, "gzip"},
		{"explicit lower q beats wildcard", []string{"*;q=0.8, br;q=0.2"}, brFirst, "gzip"},
		{"explicit positive beats wildcard exclusion", []string{"*;q=0, gzip;q=0.1"}, brFirst, "gzip"},
		{"wildcard exclusion rejects implicit identity", []string{"*;q=0"}, brFirst, ""},
		{"explicit identity overrides wildcard exclusion", []string{"*;q=0, identity;q=0.1"}, brFirst, "identity"},
		{"implicit identity is fallback only", []string{"br;q=0.001"}, brFirst, "br"},
		{"implicit identity after excluded codings", []string{"br;q=0, gzip;q=0.000"}, brFirst, "identity"},
		{"explicit identity wins over lower coding", []string{"gzip;q=.1, identity;q=.2"}, brFirst, "identity"},
		{"explicit identity loses equal tie", []string{"identity;q=0.250, gzip;q=0.25"}, brFirst, "gzip"},
		{"explicit identity loses higher coding", []string{"identity;q=.2, gzip;q=.3"}, brFirst, "gzip"},
		{"explicit identity exclusion", []string{"identity;q=0, *;q=0.2"}, brFirst, "br"},
		{"no acceptable representation", []string{"br;q=0, gzip;q=0, identity;q=0"}, brFirst, ""},
		{"unavailable positive coding", []string{"br, identity;q=0"}, gzipOnly, ""},
		{"identity with no encoders", []string{"*;q=0.5"}, nil, "identity"},
		{"identity excluded with no encoders", []string{"gzip, identity;q=0"}, nil, ""},
		{"duplicates take highest weight", []string{"br;q=0.4, gzip;q=0.7", "br;q=0.8"}, brFirst, "br"},
		{"malformed q does not fall through to wildcard", []string{"br;q=two, *;q=1"}, brFirst, "gzip"},
		{"duplicate q parameters invalid", []string{"br;q=1;q=1, gzip;q=0.5"}, brFirst, "gzip"},
		{"bare q parameter invalid", []string{"br;q, gzip;q=0.5"}, brFirst, "gzip"},
		{"unrecognized parameter ignored", []string{"br;option=1, gzip;q=0.5"}, brFirst, "br"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := SelectCoding(tt.values, tt.codings); got != tt.want {
				t.Errorf("SelectCoding(%q, %q) = %q; want %q", tt.values, tt.codings, got, tt.want)
			}
		})
	}
}

func TestParseWeight(t *testing.T) {
	for input, want := range map[string]int{
		"1": 1000, "1.": 1000, "1.000": 1000,
		"0": 0, "0.": 0, "0.5": 500, ".5": 500, "0.051": 51, "0.001": 1, "0.999": 999,
		"": 0, ".": 0, "0.0001": 0, "1.001": 0, "2": 0, "-0.1": 0, "+1": 0,
		"NaN": 0, "Inf": 0, "01": 0, "1e0": 0, "0.4.2": 0, `"0.4"`: 0,
	} {
		if got := parseWeight(input); got != want {
			t.Errorf("parseWeight(%q) = %d; want %d", input, got, want)
		}
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	for _, coding := range []string{"br", "gzip", "zstd", "identity"} {
		t.Run(coding, func(t *testing.T) {
			t.Parallel()
			for _, body := range [][]byte{nil, {0x00, 0xFF, 0xFE}, bytes.Repeat([]byte("Dram response text\n"), 1024)} {
				encoded := Encode(coding, body)
				if again := Encode(coding, body); !bytes.Equal(encoded, again) {
					t.Fatalf("%s output not deterministic", coding)
				}
				var reader io.Reader = bytes.NewReader(encoded)
				switch coding {
				case "br":
					reader = brotli.NewReader(reader)
				case "zstd":
					if !bytes.HasPrefix(encoded, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
						t.Fatalf("zstd output is missing the standard frame magic: %x", encoded)
					}
					decoder, err := zstd.NewReader(reader, zstd.WithDecoderConcurrency(1))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(decoder.Close)
					reader = decoder
				case "gzip":
					gzipReader, err := gzip.NewReader(reader)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { gzipReader.Close() })
					reader = gzipReader
				}
				got, err := io.ReadAll(reader)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, body) {
					t.Errorf("decoded %d bytes; want %d original bytes", len(got), len(body))
				}
			}
		})
	}
}

func TestEncodePreservesGzipBytes(t *testing.T) {
	body := bytes.Repeat([]byte("the same gzip representation"), 100)
	var previous bytes.Buffer
	// Dram's earlier Ard gzip_bytes used a single write to gzip.NewWriter.
	writer := gzip.NewWriter(&previous)
	if _, err := writer.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got := Encode("gzip", body); !bytes.Equal(got, previous.Bytes()) {
		t.Fatal("gzip wire representation changed")
	}
}

func TestNegotiatedGzipReusesWritersWithoutChangingRepresentations(t *testing.T) {
	// Include empty, short, and multi-window inputs so resetting a writer
	// cannot accidentally retain the previous header, dictionary, or trailer.
	payloads := [][]byte{nil, {0x00, 0xff, 0x00}, bytes.Repeat([]byte("prior data stays private "), 3000)}
	for n := range 16 {
		payloads = append(payloads, bytes.Repeat(fmt.Appendf(nil, "response-%02d ", n), 17*(n+1)))
	}
	expected := make([][]byte, len(payloads))
	tags := make([]string, len(payloads))
	for i, payload := range payloads {
		expected[i] = Encode("gzip", payload)
		tags[i] = RepresentationETag("gzip", expected[i])
	}
	var concurrent sync.WaitGroup
	for worker := range 4 * cap(encodeSlots) {
		concurrent.Go(func() {
			for n := range 2 * len(payloads) {
				i := (n + worker) % len(payloads)
				got := EncodeNegotiated("gzip", payloads[i])
				if !bytes.Equal(got, expected[i]) || RepresentationETag("gzip", got) != tags[i] {
					t.Errorf("worker %d: payload %d produced a different gzip representation", worker, i)
					return
				}
			}
		})
	}
	concurrent.Wait()
}

func TestEncodeUnknownCodingPanicsWithoutLeakingSlot(t *testing.T) {
	for range cap(encodeSlots) + 1 {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("Encode should panic on an unsupported coding")
				}
			}()
			Encode("invalid", nil)
		}()
	}
	if occupied := len(encodeSlots); occupied != 0 {
		t.Errorf("%d encoder slots leaked", occupied)
	}
}

func TestMatchesIfNoneMatch(t *testing.T) {
	for _, tt := range []struct {
		name   string
		values []string
		etag   string
		want   bool
	}{
		{"none", nil, `"a"`, false},
		{"strong", []string{`"a"`}, `"a"`, true},
		{"weak request", []string{`W/"a"`}, `"a"`, true},
		{"weak response", []string{`"a"`}, `W/"a"`, true},
		{"comma is opaque", []string{`"x", W/"a,b", "y"`}, `"a,b"`, true},
		{"backslash is opaque", []string{`"a\b"`}, `"a\b"`, true},
		{"multiple fields and empty list elements", []string{`"x"`, ` , "a",  `}, `"a"`, true},
		{"wildcard", []string{" \t* "}, "", true},
		{"empty opaque tag", []string{`W/""`}, `""`, true},
		{"case sensitive", []string{`"A"`}, `"a"`, false},
		{"no unquoted tags", []string{"a"}, "a", false},
		{"no wildcard prefix", []string{"*legacy"}, `"a"`, false},
		{"no mixed wildcard", []string{`"x", *`}, `"a"`, false},
		{"no suffix matching", []string{`"a"extra`}, `"a"`, false},
		{"no missing separator", []string{`"a" "b"`}, `"a"`, false},
		{"no spaces inside tag", []string{`"a b"`}, `"a b"`, false},
		{"no unterminated quote", []string{`"x, "a"`}, `"a"`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := MatchesIfNoneMatch(tt.values, tt.etag); got != tt.want {
				t.Errorf("MatchesIfNoneMatch(%q, %q) = %t; want %t", tt.values, tt.etag, got, tt.want)
			}
		})
	}
}

func TestRepresentationETag(t *testing.T) {
	body := []byte("body")
	got := RepresentationETag("gzip", body)
	if !regexp.MustCompile(`^"[0-9a-f]{64}"$`).MatchString(got) {
		t.Fatalf("ETag %q is not a strong quoted SHA-256 digest", got)
	}
	if got != RepresentationETag("gzip", body) {
		t.Error("identical bytes and coding must give identical validators")
	}
	if got == RepresentationETag("br", body) {
		t.Error("different coding must give a different validator even for the same bytes")
	}
	if got == RepresentationETag("gzip", []byte("Body")) {
		t.Error("different bytes must give a different validator even for the same coding")
	}
}
