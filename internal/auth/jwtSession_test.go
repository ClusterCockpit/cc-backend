// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.
package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testSessionKey = []byte("0123456789abcdef0123456789abcdef")

const (
	testIssuer   = "https://portal.example.com/"
	testAudience = "https://cc.example.com/"
)

// sessionClaims returns valid session login claims; overrides replace or, with
// a nil value, delete individual claims.
func sessionClaims(overrides jwt.MapClaims) jwt.MapClaims {
	claims := jwt.MapClaims{
		"sub":   "alice",
		"roles": []string{"user"},
		"exp":   time.Now().Add(5 * time.Minute).Unix(),
	}
	for k, v := range overrides {
		if v == nil {
			delete(claims, k)
		} else {
			claims[k] = v
		}
	}
	return claims
}

func sessionLogin(t *testing.T, cfg *JWTAuthConfig, method jwt.SigningMethod, claims jwt.MapClaims) error {
	t.Helper()
	setJwtConfig(t, cfg)

	token, err := jwt.NewWithClaims(method, claims).SignedString(testSessionKey)
	require.NoError(t, err)

	ja := &JWTSessionAuthenticator{loginTokenKey: testSessionKey}
	r := httptest.NewRequest(http.MethodPost, "/jwt-login?login-token="+url.QueryEscape(token), nil)
	user, err := ja.Login(nil, httptest.NewRecorder(), r)
	if err == nil {
		require.NotNil(t, user)
		assert.Equal(t, "alice", user.Username)
	}
	return err
}

func TestJWTSessionLoginClaimChecks(t *testing.T) {
	noChecks := &JWTAuthConfig{}
	issChecked := &JWTAuthConfig{SessionIssuer: testIssuer}
	audChecked := &JWTAuthConfig{SessionAudience: testAudience}

	tests := []struct {
		name   string
		cfg    *JWTAuthConfig
		method jwt.SigningMethod
		claims jwt.MapClaims
		ok     bool
	}{
		{"valid HS256 token", noChecks, jwt.SigningMethodHS256, sessionClaims(nil), true},
		{"valid HS512 token", noChecks, jwt.SigningMethodHS512, sessionClaims(nil), true},
		{"HS384 is not accepted", noChecks, jwt.SigningMethodHS384, sessionClaims(nil), false},
		{"token without exp", noChecks, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"exp": nil}), false},
		{"expired token", noChecks, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"exp": time.Now().Add(-time.Minute).Unix()}), false},
		{"keys unset: any iss and aud", noChecks, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"iss": "elsewhere", "aud": "other"}), true},

		{"session-issuer: matching iss", issChecked, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"iss": testIssuer}), true},
		{"session-issuer: wrong iss", issChecked, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"iss": "https://evil.example.com/"}), false},
		{"session-issuer: missing iss", issChecked, jwt.SigningMethodHS256, sessionClaims(nil), false},
		{"session-issuer: no trailing slash", issChecked, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"iss": "https://portal.example.com"}), false},

		{"session-audience: matching aud", audChecked, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"aud": testAudience}), true},
		{"session-audience: aud list containing it", audChecked, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"aud": []string{"https://other.example.com/", testAudience}}), true},
		{"session-audience: wrong aud", audChecked, jwt.SigningMethodHS256, sessionClaims(jwt.MapClaims{"aud": "https://other.example.com/"}), false},
		{"session-audience: missing aud", audChecked, jwt.SigningMethodHS256, sessionClaims(nil), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := sessionLogin(t, tc.cfg, tc.method, tc.claims)
			if tc.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}
