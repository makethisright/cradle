package main

import (
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

var testPrefixes = []urlPrefix{
	{"https://api.github.com", "https://gh.test/api/v3"},
	{"https://uploads.github.com", "https://gh.test/api/uploads"},
}

func TestURLRewriter(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"url", `{"url":"https://api.github.com/user"}`, `{"url":"https://gh.test/api/v3/user"}`},
		{"suffix", `{"upload_url":"https://uploads.github.com/a{?name}"}`, `{"upload_url":"https://gh.test/api/uploads/a{?name}"}`},
		{"whole value", `{"url":"https://api.github.com","a":1}`, `{"url":"https://gh.test/api/v3","a":1}`},
		{"space", "{ \"url\" :\n\t\"https://api.github.com/\" }", "{ \"url\" :\n\t\"https://gh.test/api/v3/\" }"},
		{"nested", `[{"a":[{"b_url":"https://api.github.com/x"}]}]`, `[{"a":[{"b_url":"https://gh.test/api/v3/x"}]}]`},
		{"after a rewrite", `{"url":"https://api.github.com/\"","url":"https://api.github.com/b"}`, `{"url":"https://gh.test/api/v3/\"","url":"https://gh.test/api/v3/b"}`},
		{"other host", `{"url":"https://api.github.com.evil.test/"}`, ""},
		{"other key", `{"body":"https://api.github.com/","curl":"https://api.github.com/","xurl":"https://api.github.com/"}`, ""},
		{"not at the start", `{"url":"see https://api.github.com/"}`, ""},
		{"JSON in text", `{"body":"{\"url\":\"https://api.github.com/\"}"}`, ""},
		{"text that ends in a key", `{"body":"\\\"url","a":"https://api.github.com/"}`, ""},
		{"key with a quote", `{"a\"url":"https://api.github.com/"}`, ""},
		{"value named url", `{"a":"url","b":"https://api.github.com/"}`, ""},
		{"array of URLs", `{"url":["https://api.github.com/"]}`, ""},
		{"null", `{"url":null,"a":"https://api.github.com/"}`, ""},
		{"empty", `{"url":"","a_url":"\\"}`, ""},
		{"short", `{"url":"https://api"}`, ""},
		{"escape in prefix", `{"url":"https:\/\/api.github.com/"}`, ""},
		{"numbers and order", `{"z":9007199254740993,"a":1.0,"b":"\u003c<&"}`, ""},
		{"cut off", `{"url":"https://api.git`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			want := c.want
			if want == "" {
				want = c.in
			}
			for name, src := range map[string]io.Reader{
				"whole":         strings.NewReader(c.in),
				"byte by byte":  iotest.OneByteReader(strings.NewReader(c.in)),
				"EOF with data": iotest.DataErrReader(strings.NewReader(c.in)),
			} {
				got, err := io.ReadAll(newURLRewriter(io.NopCloser(src), testPrefixes...))
				if err != nil || string(got) != want {
					t.Errorf("%s: got %s, %v, want %s", name, got, err, want)
				}
			}
		})
	}
}

func TestURLRewriterError(t *testing.T) {
	broken := errors.New("broken")
	src := io.MultiReader(strings.NewReader(`{"url":"https://api`), iotest.ErrReader(broken))
	got, err := io.ReadAll(newURLRewriter(io.NopCloser(src), testPrefixes...))
	if string(got) != `{"url":"https://api` || !errors.Is(err, broken) {
		t.Errorf("got %s, %v", got, err)
	}
}

func FuzzURLRewriter(f *testing.F) {
	f.Add(`{"url":"https://api.github.com/a","b":["\\",{"c_url":"https://uploads.github.com"}]}`)
	f.Fuzz(func(t *testing.T, in string) {
		got, err := io.ReadAll(newURLRewriter(io.NopCloser(strings.NewReader(in)), testPrefixes...))
		if err != nil {
			t.Fatal(err)
		}
		if json.Valid([]byte(in)) != json.Valid(got) {
			t.Fatalf("%q became %q", in, got)
		}
		same, _ := io.ReadAll(newURLRewriter(io.NopCloser(strings.NewReader(in))))
		if string(same) != in {
			t.Fatalf("without prefixes, %q became %q", in, same)
		}
	})
}

// TestURLRewriterMemory reads 8 MiB, of which it may not keep more than a
// small part.
func TestURLRewriterMemory(t *testing.T) {
	entry := `{"path":"a/b","size":1,"url":"https://api.github.com/repos/o/r/git/blobs/0123456789"},`
	n := 8 << 20 / len(entry)
	readers := make([]io.Reader, 0, n/1024)
	chunk := strings.Repeat(entry, 1024)
	for range n / 1024 {
		readers = append(readers, strings.NewReader(chunk))
	}
	r := newURLRewriter(io.NopCloser(io.MultiReader(readers...)), testPrefixes...)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Errorf("allocated %d bytes", got)
	}
}
