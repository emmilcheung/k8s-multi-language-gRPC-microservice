package postgres

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

var (
	zoneIDForm   = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	rowIndexForm = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

// zoneNodeID reports whether a layout node is a zone's and, if so, the zone id
// in lower case. Saving and deleting both use it, so their order does not matter.
//
// A zone node is exactly what the clients write:
//
//	{"id": <uuid>, "position": {"x": <n>, "y": <n>}, "data": {}}
//
// where data may instead hold {"rowOffsets": {<row index>: <n>, ...}} and the
// node may also have "size": {"width": <n>, "height": <n>}. A node that differs
// anywhere, including by a null or an extra key, is something else and is stored
// as sent, even when its id is a zone's.
func zoneNodeID(node json.RawMessage) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(node))
	dec.UseNumber() // a number no client can write must not fail the decode
	var value any
	if dec.Decode(&value) != nil {
		return "", false
	}
	n, ok := value.(map[string]any)
	if !ok {
		return "", false
	}
	keys := 3
	if size, present := n["size"]; present {
		if !isNumberPair(size, "width", "height") {
			return "", false
		}
		keys++
	}
	id, ok := n["id"].(string)
	if !ok || !zoneIDForm.MatchString(id) || len(n) != keys ||
		!isNumberPair(n["position"], "x", "y") || !isZoneData(n["data"]) {
		return "", false
	}
	return strings.ToLower(id), true
}

func isNumber(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	_, err := n.Float64()
	return err == nil
}

func isNumberPair(v any, first, second string) bool {
	m, ok := v.(map[string]any)
	return ok && len(m) == 2 && isNumber(m[first]) && isNumber(m[second])
}

func isZoneData(v any) bool {
	data, ok := v.(map[string]any)
	if !ok {
		return false
	}
	if len(data) == 0 {
		return true
	}
	offsets, ok := data["rowOffsets"].(map[string]any)
	if !ok || len(data) != 1 {
		return false
	}
	for row, offset := range offsets {
		if !rowIndexForm.MatchString(row) || !isNumber(offset) {
			return false
		}
	}
	return true
}

// pruneLayout removes the zone nodes that drop selects. It reports false, with
// the layout untouched, when there is nothing to remove, which includes a layout
// that has no node list.
func pruneLayout(layout json.RawMessage, drop func(zoneID string) bool) (json.RawMessage, bool, error) {
	var top map[string]json.RawMessage
	var nodes []json.RawMessage
	if json.Unmarshal(layout, &top) != nil || json.Unmarshal(top["nodes"], &nodes) != nil {
		return layout, false, nil
	}
	kept := make([]json.RawMessage, 0, len(nodes))
	for _, node := range nodes {
		if id, ok := zoneNodeID(node); ok && drop(id) {
			continue
		}
		kept = append(kept, node)
	}
	if len(kept) == len(nodes) {
		return layout, false, nil
	}
	list, err := json.Marshal(kept)
	if err != nil {
		return nil, false, err
	}
	top["nodes"] = list
	pruned, err := json.Marshal(top)
	if err != nil {
		return nil, false, err
	}
	return pruned, true, nil
}

// Compare every node bearing a zone id, including duplicates, extra fields
// and removed nodes. Both inputs come from PostgreSQL's jsonb representation.
func layoutByID(layout json.RawMessage) map[string][]string {
	var doc map[string]json.RawMessage
	var nodes []json.RawMessage
	if json.Unmarshal(layout, &doc) != nil || json.Unmarshal(doc["nodes"], &nodes) != nil {
		return nil
	}
	byID := make(map[string][]string)
	for _, raw := range nodes {
		var node map[string]json.RawMessage
		var id string
		if json.Unmarshal(raw, &node) == nil && json.Unmarshal(node["id"], &id) == nil {
			id = strings.ToLower(id)
			byID[id] = append(byID[id], string(raw))
		}
	}
	return byID
}
