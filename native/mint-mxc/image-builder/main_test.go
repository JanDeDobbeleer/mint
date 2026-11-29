package main

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestCanonicalTarLongAndUnicodePaths(t *testing.T) {
	var data bytes.Buffer
	writer := &canonicalTar{out: &data}
	name := "usr/local/go/" + strings.Repeat("long/", 25) + "Þ.go"
	header := &tar.Header{Name: name, Mode: 0644, Typeflag: tar.TypeReg, Size: 7}
	if err := writer.entry(header, strings.NewReader("content")); err != nil {
		t.Fatal(err)
	}
	if err := writer.finish(); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&data)
	got, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(reader)
	if err != nil || got.Name != name || string(content) != "content" {
		t.Fatalf("entry name=%q content=%q error=%v", got.Name, content, err)
	}
}

func TestCanonicalTarRejectsUnsupportedEntries(t *testing.T) {
	for _, header := range []*tar.Header{
		{Name: "device", Typeflag: tar.TypeChar},
		{Name: "extended", Typeflag: tar.TypeReg, PAXRecords: map[string]string{"custom": "value"}},
	} {
		writer := &canonicalTar{out: io.Discard}
		if err := writer.entry(header, strings.NewReader("")); err == nil {
			t.Fatalf("accepted unsupported header %#v", header)
		}
	}
}
