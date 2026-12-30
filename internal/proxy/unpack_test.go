package proxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"io"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func packers() map[string]func(io.Writer) io.WriteCloser {
	return map[string]func(io.Writer) io.WriteCloser{
		"gzip":     func(w io.Writer) io.WriteCloser { return gzip.NewWriter(w) },
		"deflate":  func(w io.Writer) io.WriteCloser { return zlib.NewWriter(w) },
		" Deflate": func(w io.Writer) io.WriteCloser { z, _ := flate.NewWriter(w, 5); return z },
		"br":       func(w io.Writer) io.WriteCloser { return brotli.NewWriter(w) },
		"zstd":     func(w io.Writer) io.WriteCloser { z, _ := zstd.NewWriter(w); return z },
	}
}

func packedWith(packer func(io.Writer) io.WriteCloser, content []byte) []byte {
	var out bytes.Buffer
	z := packer(&out)
	_, _ = z.Write(content)
	z.Close()
	return out.Bytes()
}

func TestUnpacked(t *testing.T) {
	for encoding, packer := range packers() {
		pack := func(content []byte) []byte { return packedWith(packer, content) }
		packed := pack([]byte("some readable text"))
		for _, named := range []string{encoding, "identity, " + encoding, encoding + ","} {
			if got, whole, open := unpacked(packed, named); string(got) != "some readable text" || !whole || !open {
				t.Errorf("%s: %q %v %v", named, got, whole, open)
			}
		}
		twice := encoding + "," + encoding
		if got, whole, open := unpacked(pack(packed), twice); string(got) != "some readable text" || !whole || !open {
			t.Errorf("%s: %q %v %v", twice, got, whole, open)
		}
		if got, _, open := unpacked(pack(packed), "x-other, "+encoding); string(got) != string(packed) || open {
			t.Errorf("%s in something else: %q %v", encoding, got, open)
		}
		if got, whole, open := unpacked(pack(make([]byte, 20<<20)), encoding); len(got) != bodyLimit || whole || !open {
			t.Errorf("%s: a bomb gave %d bytes, whole: %v %v", encoding, len(got), whole, open)
		}
		if got, whole, open := unpacked([]byte("plain text"), encoding); string(got) != "plain text" || !whole || open {
			t.Errorf("%s: a false encoding gave %q %v %v", encoding, got, whole, open)
		}
		// The client got what comes after the end, and it is not in the history.
		for _, more := range []string{"\n", "\x00\x00", "more", string(packed), strings.Repeat("a", 9999)} {
			if got, whole, _ := unpacked(append(bytes.Clone(packed), more...), encoding); whole && len(got) != 36 {
				t.Errorf("%s: %d bytes after the end are missing without a word", encoding, len(more))
			}
		}
		if encoding == "gzip" || encoding == "zstd" {
			if got, _, _ := unpacked(append(bytes.Clone(packed), packed...), encoding); len(got) != 36 {
				t.Errorf("%s: two parts gave %q", encoding, got)
			}
		}
	}
	often, encodings := []byte("x"), "gzip"
	for i := range mostEncodings + 1 {
		often = packedWith(packers()["gzip"], often)
		if _, _, open := unpacked(often, encodings); open != (i < mostEncodings) {
			t.Errorf("packed %d times: %v", i+1, open)
		}
		encodings += ", gzip"
	}
}

func TestABodyThatStaysPackedIsNamed(t *testing.T) {
	const answer = "HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nContent-Encoding: x-other\r\nContent-Length: 1\r\n\r\n"
	const named = "the body of the answer could not be unpacked completely, see its Content-Encoding"
	for method, wanted := range map[string]any{"GET": named, "HEAD": nil} {
		found := recorded(t, nil, method+" / HTTP/1.1\r\n\r\n", answer+map[string]string{"GET": "x"}[method])
		if note := found[0].record().row[columnError]; note != wanted {
			t.Errorf("%s: %v", method, note)
		}
	}
	// Servers and what is before them both name the encoding, and one of them applied it.
	const said = `{"token":"s3cr3t-value"}`
	found := recorded(t, http2Reader,
		frame(frameHeaders, flagEndHeaders|flagEndStream, 1, fields(":method", "GET", ":path", "/")),
		frame(frameHeaders, flagEndHeaders, 1, fields(":status", "200", "content-encoding", "gzip", "content-encoding", "gzip"))+
			frame(frameData, flagEndStream, 1, packedWith(packers()["gzip"], []byte(said))))
	row := found[0].record().row
	if response, _ := row[columnResponse].([]byte); row[columnError] != named || !strings.HasSuffix(string(response), "\r\n\r\n"+said) {
		t.Errorf("HTTP/2: %v %q", row[columnError], response)
	}
}

func TestTextAndExtension(t *testing.T) {
	if got := text("ä\xff\x00"); got != "ä\\xff\x00" {
		t.Errorf("%q", got)
	}
	for path, want := range map[string]string{"/a.php": "php", "/a.b/c": "", "/.bashrc": "", "/x.tar.gz/": "gz", "/a.": "", "": ""} {
		if got := extension(path); got != want {
			t.Errorf("%s: %q instead of %q", path, got, want)
		}
	}
}
