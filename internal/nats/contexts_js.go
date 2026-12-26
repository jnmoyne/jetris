//go:build js

package nats

// ListContexts: a browser cannot read the NATS CLI's files.
func ListContexts() (names []string, selected string, err error) {
	return nil, "", nil
}

func ContextURL(name string) string { return "" }
