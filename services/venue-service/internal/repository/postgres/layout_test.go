package postgres

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestZoneNodeID_AcceptsOnlyTheCompleteSavedForm(t *testing.T) {
	const id = "3f2b8c1a-9d4e-4f6a-8b2c-1a5e7d9f0b3c"
	const upper = "3F2B8C1A-9D4E-4F6A-8B2C-1A5E7D9F0B3C"
	const head = `{"id":"` + id + `","position":{"x":1,"y":-2.5},"data":{}`

	for _, node := range []string{
		head + `}`,
		`{"id":"` + upper + `","position":{"x":1,"y":2},"data":{}}`,
		head + `,"size":{"width":360,"height":162}}`,
		`{"id":"` + id + `","position":{"x":1e2,"y":0},"data":{"rowOffsets":{}}}`,
		`{"id":"` + id + `","position":{"x":1,"y":2},"data":{"rowOffsets":{"0":4,"12":-3.5}},"size":{"width":1,"height":2}}`,
	} {
		got, ok := zoneNodeID(json.RawMessage(node))
		assert.True(t, ok, node)
		assert.Equal(t, id, got, node)
	}

	at := func(position, data, rest string) string {
		return `{"id":"` + id + `","position":` + position + `,"data":` + data + rest + `}`
	}
	const pos = `{"x":1,"y":2}`
	others := []string{
		``, `null`, `7`, `"` + id + `"`, `[]`, `{}`, `{"id":`,
		`{"position":` + pos + `,"data":{}}`,
		`{"id":null,"position":` + pos + `,"data":{}}`,
		`{"id":7,"position":` + pos + `,"data":{}}`,
		`{"id":"stage","position":` + pos + `,"data":{}}`,
		`{"id":" ` + id + `","position":` + pos + `,"data":{}}`,
		`{"ID":"` + id + `","position":` + pos + `,"data":{}}`,
		`{"id":"` + id + `","position":` + pos + `}`,
		`{"id":"` + id + `","data":{}}`,
		head + `,"type":null}`,
		head + `,"type":""}`,
		head + `,"type":"stage"}`,
		head + `,"type":"sectionNode"}`,
		head + `,"label":null}`,
	}
	for _, position := range []string{
		`null`, `[1,2]`, `"1,2"`, `{}`, `{"x":1}`, `{"x":1,"z":2}`, `{"x":"1","y":2}`, `{"x":1,"y":null}`,
		`{"x":1,"y":1e999}`, `{"x":1,"y":2,"z":0}`, `{"x":1,"y":2,"label":"Bar"}`, `{"X":1,"Y":2}`,
	} {
		others = append(others, at(position, `{}`, ``))
	}
	for _, data := range []string{
		`null`, `[]`, `""`, `0`, `{"kind":"stage"}`, `{"rowOffsets":null}`, `{"rowOffsets":[]}`,
		`{"rowOffsets":"0"}`, `{"rowOffsets":{},"kind":"stage"}`, `{"rowOffsets":{"0":"4"}}`,
		`{"rowOffsets":{"0":null}}`, `{"rowOffsets":{"0":{}}}`, `{"rowOffsets":{"front":4}}`,
		`{"rowOffsets":{"-1":4}}`, `{"rowOffsets":{"01":4}}`, `{"rowOffsets":{"0":1e999}}`,
	} {
		others = append(others, at(pos, data, ``))
	}
	for _, size := range []string{
		`null`, `"360x162"`, `[360,162]`, `{}`, `{"width":360}`, `{"width":"360","height":162}`,
		`{"width":360,"height":null}`, `{"width":360,"height":162,"depth":1}`, `{"width":360,"depth":1}`,
	} {
		others = append(others, at(pos, `{}`, `,"size":`+size))
	}
	for _, node := range others {
		_, ok := zoneNodeID(json.RawMessage(node))
		assert.False(t, ok, node)
	}
}

func TestPruneLayout_LeavesWhatItDoesNotRemoveAsSent(t *testing.T) {
	all := func(string) bool { return true }
	for _, layout := range []string{``, `null`, `[]`, `7`, `{}`, `{"nodes":null}`, `{"nodes":{}}`, `{"nodes":[ 1.50 ]}`} {
		got, changed, err := pruneLayout(json.RawMessage(layout), all)
		assert.NoError(t, err, layout)
		assert.False(t, changed, layout)
		assert.Equal(t, layout, string(got))
	}

	got, changed, err := pruneLayout(json.RawMessage(`{"viewport":{"zoom":2},"nodes":[`+
		`{"id":"3f2b8c1a-9d4e-4f6a-8b2c-1a5e7d9f0b3c","position":{"x":1,"y":2},"data":{}},{"big":12345678901234567890}]}`), all)
	assert.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, `{"nodes":[{"big":12345678901234567890}],"viewport":{"zoom":2}}`, string(got))
}
