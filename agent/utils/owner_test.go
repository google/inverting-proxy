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
	"testing"
)

func encodeTestJWT(headerJSON, payloadJSON, sig string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(headerJSON)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(payloadJSON)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(sig))
}

func TestNormalizeOwner(t *testing.T) {
	validHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	validPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"accounts.example.com:12345"}`))
	validSig := base64.RawURLEncoding.EncodeToString([]byte("sig-bytes"))
	stdB64Email := base64.StdEncoding.EncodeToString([]byte("alice@example.com"))
	// "AR" in unpadded base64url has non-zero trailing pad bits (0x01 with low bit 1).
	nonCanonicalSig := "AR"
	paddedSig := base64.URLEncoding.EncodeToString([]byte("s"))

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty_string", raw: "", want: ""},
		{name: "spaces_only", raw: "   ", want: "raw:   "},
		{name: "tabs_and_newline_only", raw: "\t\n", want: "raw:\t\n"},
		{name: "raw_email", raw: "alice@example.com", want: "raw:alice@example.com"},
		{name: "multi_dot_email", raw: "a.b.c@example.com", want: "raw:a.b.c@example.com"},
		{name: "base64_email", raw: stdB64Email, want: "raw:" + stdB64Email},
		{name: "sha256_user_hash", raw: "user-0123456789abcdef0123456789abcdef", want: "raw:user-0123456789abcdef0123456789abcdef"},
		{name: "domain_separation_literal_sub", raw: "accounts.example.com:12345", want: "raw:accounts.example.com:12345"},
		{name: "domain_separation_jwt_prefix_literal", raw: "jwt-sub:alice", want: "raw:jwt-sub:alice"},
		{
			name: "rs256_jwt_standard_typ",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":"accounts.example.com:12345"}`, "sig-1"),
			want: "jwt-sub:accounts.example.com:12345",
		},
		{
			name: "rs256_jwt_lowercase_typ",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"jwt"}`, `{"sub":"accounts.example.com:12345"}`, "sig-2"),
			want: "jwt-sub:accounts.example.com:12345",
		},
		{
			name: "rs256_jwt_empty_typ",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":""}`, `{"sub":"user-abc"}`, "sig-3"),
			want: "jwt-sub:user-abc",
		},
		{
			name: "rs256_jwt_omitted_typ_with_kid",
			raw:  encodeTestJWT(`{"alg":"RS256","kid":"key-2026"}`, `{"sub":"user-abc","email":"alice@example.com","groups":["g1","g2"],"ip":"192.0.2.1"}`, "sig-4"),
			want: "jwt-sub:user-abc",
		},
		{
			name: "rs256_jwt_preserves_sub_case_and_padding",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":" Alice "}`, "sig-5"),
			want: "jwt-sub: Alice ",
		},
		{
			name: "reject_alg_none",
			raw:  encodeTestJWT(`{"alg":"none","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"none","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_alg_hs256",
			raw:  encodeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_alg_lowercase_rs256",
			raw:  encodeTestJWT(`{"alg":"rs256","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"rs256","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_missing_alg",
			raw:  encodeTestJWT(`{"typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_uppercase_ALG_key",
			raw:  encodeTestJWT(`{"ALG":"RS256","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"ALG":"RS256","typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_non_string_alg",
			raw:  encodeTestJWT(`{"alg":256,"typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":256,"typ":"JWT"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_typ_at_jwt",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"at+jwt"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"at+jwt"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_typ_jose",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JOSE"}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"JOSE"}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_typ_null",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":null}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":null}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_typ_numeric",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":1}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":1}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_typ_bool",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":true}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":true}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_empty_signature",
			raw:  validHdr + "." + validPayload + ".",
			want: "raw:" + validHdr + "." + validPayload + ".",
		},
		{
			name: "reject_empty_header",
			raw:  "." + validPayload + "." + validSig,
			want: "raw:." + validPayload + "." + validSig,
		},
		{
			name: "reject_empty_payload",
			raw:  validHdr + ".." + validSig,
			want: "raw:" + validHdr + ".." + validSig,
		},
		{
			name: "reject_typ_whitespace",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"   "}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"   "}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_padded_header",
			raw:  base64.URLEncoding.EncodeToString([]byte(`{"alg":"RS256"} `)) + "." + validPayload + "." + validSig,
			want: "raw:" + base64.URLEncoding.EncodeToString([]byte(`{"alg":"RS256"} `)) + "." + validPayload + "." + validSig,
		},
		{
			name: "reject_padded_payload",
			raw:  validHdr + "." + base64.URLEncoding.EncodeToString([]byte(`{"sub":"a"}`)) + "." + validSig,
			want: "raw:" + validHdr + "." + base64.URLEncoding.EncodeToString([]byte(`{"sub":"a"}`)) + "." + validSig,
		},
		{
			name: "reject_trailing_json_in_header",
			raw:  encodeTestJWT(`{"alg":"RS256"}{}`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256"}{}`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_padded_signature",
			raw:  validHdr + "." + validPayload + "." + paddedSig,
			want: "raw:" + validHdr + "." + validPayload + "." + paddedSig,
		},
		{
			name: "reject_non_canonical_trailing_bits",
			raw:  validHdr + "." + validPayload + "." + nonCanonicalSig,
			want: "raw:" + validHdr + "." + validPayload + "." + nonCanonicalSig,
		},
		{
			name: "reject_standard_base64_chars",
			raw:  validHdr + "." + validPayload + ".ab+cd/ef",
			want: "raw:" + validHdr + "." + validPayload + ".ab+cd/ef",
		},
		{
			name: "reject_embedded_newline",
			raw:  validHdr + "\n." + validPayload + "." + validSig,
			want: "raw:" + validHdr + "\n." + validPayload + "." + validSig,
		},
		{
			name: "reject_embedded_carriage_return",
			raw:  validHdr + "." + validPayload + "\r." + validSig,
			want: "raw:" + validHdr + "." + validPayload + "\r." + validSig,
		},
		{
			name: "reject_one_dot",
			raw:  validHdr + "." + validPayload,
			want: "raw:" + validHdr + "." + validPayload,
		},
		{
			name: "reject_three_dots",
			raw:  validHdr + "." + validPayload + "." + validSig + ".extra",
			want: "raw:" + validHdr + "." + validPayload + "." + validSig + ".extra",
		},
		{
			name: "reject_jwe_four_dots",
			raw:  validHdr + "." + validPayload + ".iv.ct.tag",
			want: "raw:" + validHdr + "." + validPayload + ".iv.ct.tag",
		},
		{
			name: "reject_non_json_header",
			raw:  encodeTestJWT(`not-json`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`not-json`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_null_header",
			raw:  encodeTestJWT(`null`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`null`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_array_header",
			raw:  encodeTestJWT(`["RS256"]`, `{"sub":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`["RS256"]`, `{"sub":"alice"}`, "sig"),
		},
		{
			name: "reject_non_json_payload",
			raw:  encodeTestJWT(`{"alg":"RS256"}`, `not-json`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256"}`, `not-json`, "sig"),
		},
		{
			name: "reject_null_payload",
			raw:  encodeTestJWT(`{"alg":"RS256"}`, `null`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256"}`, `null`, "sig"),
		},
		{
			name: "reject_missing_sub",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"email":"alice@example.com"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"email":"alice@example.com"}`, "sig"),
		},
		{
			name: "reject_empty_sub",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":""}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":""}`, "sig"),
		},
		{
			name: "reject_whitespace_sub",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":"   \t"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":"   \t"}`, "sig"),
		},
		{
			name: "reject_non_string_sub",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":12345}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":12345}`, "sig"),
		},
		{
			name: "reject_uppercase_SUB_key",
			raw:  encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"SUB":"alice"}`, "sig"),
			want: "raw:" + encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"SUB":"alice"}`, "sig"),
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeOwner(tc.raw); got != tc.want {
				t.Errorf("NormalizeOwner(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func BenchmarkNormalizeOwner(b *testing.B) {
	jwtToken := encodeTestJWT(
		`{"alg":"RS256","kid":"key-2026","typ":"JWT"}`,
		`{"aud":"https://example.com","email":"alice@example.com","exp":1900000000,"iat":1800000000,"iss":"https://accounts.example.com","sub":"accounts.example.com:1234567890"}`,
		string(make([]byte, 256)),
	)
	b.Run("rs256_jwt", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = NormalizeOwner(jwtToken)
		}
	})
	b.Run("raw_email", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = NormalizeOwner("alice@example.com")
		}
	})
}
