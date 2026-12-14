package l3boperator

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReadServicesDocument(t *testing.T) {
	const valid = "one: [192.0.2.1]\ntwo: [192.0.2.2]\n"
	const size = int64(len(valid))
	doc, err := ReadServicesDocument(iotest.OneByteReader(strings.NewReader(valid)), size, size)
	if err != nil || len(doc.Content) != 4 {
		t.Fatalf("complete input: %v", err)
	}
	for _, r := range []io.Reader{
		strings.NewReader(valid[:size/2]),
		strings.NewReader(valid + " "),
		io.MultiReader(strings.NewReader(valid), iotest.ErrReader(io.ErrUnexpectedEOF)),
	} {
		if got, err := ReadServicesDocument(r, size, size); err == nil || got != nil {
			t.Fatal("accepted incomplete or unconfirmed input")
		}
	}
	for _, data := range []string{"", "# comment", "null", "one:", "one: [", "one: &a [1]\ntwo: *a", "one: {a: 1, a: 2}", valid + "---\n{}", valid + "---\n[", valid + "\x00", valid + "\xff"} {
		if got, err := ReadServicesDocument(strings.NewReader(data), int64(len(data)), 1024); err == nil || got != nil {
			t.Errorf("unexpected success: %q", data)
		}
	}
}
