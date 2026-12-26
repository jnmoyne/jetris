package prefs

import "encoding/json"

// load decodes a store onto v: a key it does not carry keeps v's value, and a
// missing store leaves v alone.
func load(name string, v any) error {
	data, found, err := readStore(name)
	if err != nil || !found {
		return err
	}
	return json.Unmarshal(data, v)
}

func save(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeStore(name, append(data, '\n'))
}
