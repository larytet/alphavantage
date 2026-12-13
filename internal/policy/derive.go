package policy

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// CompactPoints is how many data points outputsize=compact returns.
const CompactPoints = 100

// CanDeriveCompact tells whether a compact answer can be cut out of a full one.
func CanDeriveCompact(fn string, params map[string][]string) bool {
	return outputSizeFns[fn] && len(params["month"]) == 0 && len(params["outputsize"]) == 1 && params["outputsize"][0] == "compact"
}

type kv struct {
	key string
	val json.RawMessage
}

func orderedObject(raw []byte) ([]kv, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []kv
	for dec.More() {
		t, err := dec.Token()
		k, ok := t.(string)
		if err != nil || !ok {
			return nil, false
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, false
		}
		out = append(out, kv{k, v})
	}
	return out, true
}

func writeObject(kvs []kv) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range kvs {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(e.key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(e.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// DeriveCompact returns what outputsize=compact would answer, computed from the
// body of a full answer: the newest CompactPoints points, in the original order,
// and the "Output Size" line of the metadata changed. JSON and CSV are handled.
// ok is false when the body is not a recognisable time series.
func DeriveCompact(full []byte) (out []byte, ok bool) {
	b := bytes.TrimSpace(full)
	if len(b) == 0 {
		return nil, false
	}
	if b[0] != '{' {
		return deriveCSV(b)
	}
	top, ok := orderedObject(b)
	if !ok {
		return nil, false
	}
	found := false
	for i, e := range top {
		switch {
		case e.key == "Meta Data":
			meta, ok := orderedObject(e.val)
			if !ok {
				return nil, false
			}
			for j, m := range meta {
				if strings.Contains(m.key, "Output Size") {
					meta[j].val = json.RawMessage(`"Compact"`)
				}
			}
			top[i].val = writeObject(meta)
		case strings.HasPrefix(e.key, "Time Series"):
			points, ok := orderedObject(e.val)
			if !ok || len(points) == 0 {
				return nil, false
			}
			found = true
			if len(points) > CompactPoints {
				keys := make([]string, len(points))
				for j, p := range points {
					keys[j] = p.key
				}
				sort.Sort(sort.Reverse(sort.StringSlice(keys)))
				cut := keys[CompactPoints-1] // timestamps sort as text
				var keep []kv
				for _, p := range points {
					if p.key >= cut {
						keep = append(keep, p)
					}
				}
				points = keep
			}
			top[i].val = writeObject(points)
		}
	}
	if !found {
		return nil, false
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, writeObject(top), "", "    ") != nil {
		return nil, false
	}
	return pretty.Bytes(), true
}

func deriveCSV(b []byte) ([]byte, bool) {
	lines := bytes.SplitAfter(b, []byte("\n"))
	if len(lines) < 2 || !bytes.Contains(lines[0], []byte("timestamp")) {
		return nil, false
	}
	if len(lines) > CompactPoints+1 {
		lines = lines[:CompactPoints+1]
	}
	out := bytes.Join(lines, nil)
	if !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	return out, true
}
