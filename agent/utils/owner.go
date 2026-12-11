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
	"encoding/base64"
	"encoding/json"
	"strings"
)

const (
	ownerPrefixJWT = "jwt-sub:"
	ownerPrefixRaw = "raw:"
)

// NormalizeOwner maps a proxy-reported user identity into one of three disjoint
// namespaces: "" for unauthenticated requests, "jwt-sub:<sub>" for compact
// RS256 JWS tokens (so rotating claims/signatures keep the same owner), and
// "raw:<value>" for all other non-empty values.
func NormalizeOwner(raw string) string {
	if raw == "" {
		return ""
	}
	if sub, ok := rs256JWTSubject(raw); ok {
		return ownerPrefixJWT + sub
	}
	return ownerPrefixRaw + raw
}

func rs256JWTSubject(raw string) (string, bool) {
	// Reject CR/LF explicitly because Go's base64 decoder ignores them even in Strict mode.
	if strings.ContainsAny(raw, "\r\n") {
		return "", false
	}
	if strings.Count(raw, ".") != 2 {
		return "", false
	}
	parts := strings.Split(raw, ".")
	if parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", false
	}
	enc := base64.RawURLEncoding.Strict()
	headerBytes, err := enc.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	payloadBytes, err := enc.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	sigBytes, err := enc.DecodeString(parts[2])
	if err != nil || len(sigBytes) == 0 {
		return "", false
	}
	var header map[string]any
	if err := json.Unmarshal(headerBytes, &header); err != nil || header == nil {
		return "", false
	}
	alg, ok := header["alg"].(string)
	if !ok || alg != "RS256" {
		return "", false
	}
	if typVal, exists := header["typ"]; exists {
		typ, ok := typVal.(string)
		if !ok || (typ != "" && !strings.EqualFold(typ, "JWT")) {
			return "", false
		}
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil || payload == nil {
		return "", false
	}
	sub, ok := payload["sub"].(string)
	if !ok || strings.TrimSpace(sub) == "" {
		return "", false
	}
	return sub, true
}
