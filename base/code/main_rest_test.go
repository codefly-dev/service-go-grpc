package main

import (
	"net"

	"codefly-base/pkg/adapters"
)

// The REST face, and its supplied listener, exist only in a render that
// declares a REST endpoint; see restListener.
func init() {
	restListener = func(config *adapters.Configuration) *net.Listener { return &config.HttpListener }
}
