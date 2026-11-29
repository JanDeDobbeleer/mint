package strictjson

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeRejectsAmbiguousOrUnboundedInput(t *testing.T) {
	for _, data := range []string{
		`{"name":"first","name":"second"}`, `{"nested":{"name":1,"name":2}}`,
		`{} {}`, `{"unknown":true}`, `{"name":12}`, `{"name":"unfinished}`,
		`{"name":"` + string([]byte{0xff}) + `"}`,
		strings.Repeat("[", 66) + "null" + strings.Repeat("]", 66),
	} {
		var target struct {
			Nested any    `json:"nested"`
			Name   string `json:"name"`
		}
		require.Error(t, Decode([]byte(data), 512, &target), data)
	}
	var value any
	require.Error(t, Decode([]byte(`{}`), 1, &value))
	require.Error(t, Decode(nil, 100, &value))
}

func TestDecodeAcceptsSingleTypedDocument(t *testing.T) {
	var value struct {
		Name string `json:"name"`
	}
	require.NoError(t, Decode([]byte(" \n{\"name\":\"plain text\"} \n"), 100, &value))
	require.Equal(t, "plain text", value.Name)
}
