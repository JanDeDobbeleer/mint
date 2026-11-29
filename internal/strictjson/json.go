// Package strictjson decodes bounded, single-document JSON without ambiguous object keys.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

func Decode(data []byte, limit int, target any) error {
	if len(data) == 0 || len(data) > limit || !utf8.Valid(data) {
		return errors.New("JSON exceeds the size budget or is empty")
	}
	keys := json.NewDecoder(bytes.NewReader(data))
	if err := unique(keys, 0); err != nil {
		return errors.New("JSON is malformed, too deeply nested, or has duplicate keys")
	}
	if _, err := keys.Token(); !errors.Is(err, io.EOF) {
		return errors.New("only one JSON document is allowed")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errors.New("JSON does not match the expected fields and types")
	}
	return nil
}

func unique(decoder *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("too deeply nested")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return errors.New("duplicate or invalid key")
			}
			seen[name] = true
			if err := unique(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	case json.Delim('['):
		for decoder.More() {
			if err := unique(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	}
	return nil
}
