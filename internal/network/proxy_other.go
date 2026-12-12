//go:build !windows

package network

import "net/http"

var transport = http.DefaultTransport
