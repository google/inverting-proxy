/*
Copyright 2026 Google Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"net/http"
	"net/textproto"
	"strings"
)

const (
	// HeaderConnection is the HTTP Connection hop-by-hop header name.
	HeaderConnection = "Connection"
	// HeaderUpgrade is the HTTP Upgrade hop-by-hop header name.
	HeaderUpgrade = "Upgrade"
	// HeaderTE is the HTTP TE hop-by-hop header name.
	HeaderTE = "TE"
	// HeaderTrailer is the HTTP Trailer header name.
	HeaderTrailer = "Trailer"
	// HeaderOrigin is the HTTP Origin header name.
	HeaderOrigin = "Origin"
)

// ConnectionNominatedHeaders returns the header names listed in any Connection
// headers in h, matched case-insensitively.
func ConnectionNominatedHeaders(h http.Header) []string {
	var names []string
	for k, vals := range h {
		if !strings.EqualFold(k, HeaderConnection) {
			continue
		}
		for _, v := range vals {
			for _, field := range strings.Split(v, ",") {
				if name := textproto.TrimString(field); name != "" {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

// SanitizeClientHeaders strips untrusted user ID headers, chunked request
// trailers, and Connection-nominated hop-by-hop headers from req.
func SanitizeClientHeaders(req *http.Request) {
	if req == nil {
		return
	}
	keepUpgrade := false
	toDelete := map[string]struct{}{
		strings.ToLower(HeaderConnection): {},
		strings.ToLower(HeaderUserID):     {},
		strings.ToLower(HeaderTrailer):    {},
	}
	for _, name := range ConnectionNominatedHeaders(req.Header) {
		if strings.EqualFold(name, HeaderUpgrade) {
			keepUpgrade = true
			continue
		}
		if strings.EqualFold(name, HeaderTE) {
			continue
		}
		toDelete[strings.ToLower(name)] = struct{}{}
	}
	hasUpgrade := false
	for k, vals := range req.Header {
		if _, drop := toDelete[strings.ToLower(k)]; drop {
			delete(req.Header, k)
			continue
		}
		if strings.EqualFold(k, HeaderUpgrade) {
			for _, v := range vals {
				if v != "" {
					hasUpgrade = true
					break
				}
			}
		}
	}
	if keepUpgrade && hasUpgrade {
		req.Header.Set(HeaderConnection, HeaderUpgrade)
	}
	req.Trailer = nil
}
