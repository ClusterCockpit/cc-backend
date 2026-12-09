// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.
package auth

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ClusterCockpit/cc-backend/internal/config"
	"github.com/ClusterCockpit/cc-lib/v2/util"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCookieName = "cc-jwt"

func cookieLoginRequest(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/jwt-login", nil)
	r.AddCookie(&http.Cookie{Name: testCookieName, Value: token})
	return r
}

func TestJWTCookieSessionLoginMalformedCookie(t *testing.T) {
	setJwtConfig(t, &JWTAuthConfig{
		CookieName:   testCookieName,
		CookieIssuer: testIssuer,
	})
	ja := &JWTCookieSessionAuthenticator{}

	assert.NotPanics(t, func() {
		user, err := ja.Login(nil, httptest.NewRecorder(), cookieLoginRequest("not-a-jwt"))
		assert.Error(t, err)
		assert.Nil(t, user)
	})
}

func TestJWTCookieSessionCanLoginSkipsPasswordLogin(t *testing.T) {
	setJwtConfig(t, &JWTAuthConfig{
		CookieName:   testCookieName,
		CookieIssuer: testIssuer,
	})
	ja := &JWTCookieSessionAuthenticator{}
	r := cookieLoginRequest("stale-token")

	_, ok := ja.CanLogin(nil, "", httptest.NewRecorder(), r)
	assert.True(t, ok, "cookie login without a username")

	_, ok = ja.CanLogin(nil, "alice", httptest.NewRecorder(), r)
	assert.False(t, ok, "password login with a cookie present")
}

func TestJWTCookieSessionLoginClaimChecks(t *testing.T) {
	ownPub, ownPriv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	crossPub, crossPriv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	ja := &JWTCookieSessionAuthenticator{publicKey: ownPub, privateKey: ownPriv, publicKeyCrossLogin: crossPub}
	exp := time.Now().Add(5 * time.Minute).Unix()
	expired := time.Now().Add(-5 * time.Minute).Unix()

	tests := []struct {
		name     string
		audience string
		key      ed25519.PrivateKey
		claims   jwt.MapClaims
		ok       bool
	}{
		{"external token naming this instance", testAudience, crossPriv, jwt.MapClaims{"sub": "alice", "iss": testIssuer, "aud": testAudience, "exp": exp}, true},
		{"external token without aud", testAudience, crossPriv, jwt.MapClaims{"sub": "alice", "iss": testIssuer, "exp": exp}, false},
		{"external token for another instance", testAudience, crossPriv, jwt.MapClaims{"sub": "alice", "iss": testIssuer, "aud": "https://other.example.com/", "exp": exp}, false},
		{"external token without exp is accepted", testAudience, crossPriv, jwt.MapClaims{"sub": "alice", "iss": testIssuer, "aud": testAudience}, true},
		{"expired external token", testAudience, crossPriv, jwt.MapClaims{"sub": "alice", "iss": testIssuer, "aud": testAudience, "exp": expired}, false},
		{"cookie-audience unset: external token without aud", "", crossPriv, jwt.MapClaims{"sub": "alice", "iss": testIssuer, "exp": exp}, true},
		{"own token carries no aud", testAudience, ownPriv, jwt.MapClaims{"sub": "alice", "exp": exp}, true},
		{"untrusted issuer", testAudience, crossPriv, jwt.MapClaims{"sub": "alice", "iss": "https://evil.example.com/", "aud": testAudience, "exp": exp}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setJwtConfig(t, &JWTAuthConfig{
				CookieName:     testCookieName,
				CookieIssuer:   testIssuer,
				CookieAudience: tc.audience,
			})
			token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, tc.claims).SignedString(tc.key)
			require.NoError(t, err)

			user, err := ja.Login(nil, httptest.NewRecorder(), cookieLoginRequest(token))
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, "alice", user.Username)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestJWTCookieSessionInitTrustedIssuerAlias(t *testing.T) {
	for _, env := range []string{config.EnvJWTPublicKey, config.EnvJWTPrivateKey, config.EnvCrossLoginJWTPublicKey} {
		t.Setenv(env, "")
		t.Setenv(env+util.EnvFileSuffix, "")
	}
	keys := func(cfg *JWTAuthConfig) *JWTAuthConfig {
		pub, priv, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		cfg.CookieName = testCookieName
		cfg.PublicKey = base64.StdEncoding.EncodeToString(pub)
		cfg.PrivateKey = base64.StdEncoding.EncodeToString(priv)
		cfg.CrossLoginPublicKey = base64.StdEncoding.EncodeToString(pub)
		return cfg
	}

	t.Run("trusted-issuer alone is used as cookie-issuer", func(t *testing.T) {
		cfg := keys(&JWTAuthConfig{TrustedIssuer: testIssuer})
		setJwtConfig(t, cfg)
		require.NoError(t, (&JWTCookieSessionAuthenticator{}).Init())
		assert.Equal(t, testIssuer, cfg.CookieIssuer)
	})

	t.Run("equal keys are accepted", func(t *testing.T) {
		cfg := keys(&JWTAuthConfig{TrustedIssuer: testIssuer, CookieIssuer: testIssuer})
		setJwtConfig(t, cfg)
		assert.NoError(t, (&JWTCookieSessionAuthenticator{}).Init())
	})

	t.Run("differing keys disable cookie login", func(t *testing.T) {
		cfg := keys(&JWTAuthConfig{TrustedIssuer: testIssuer, CookieIssuer: "https://other.example.com/"})
		setJwtConfig(t, cfg)
		assert.Error(t, (&JWTCookieSessionAuthenticator{}).Init())
	})

	t.Run("no issuer at all disables cookie login", func(t *testing.T) {
		setJwtConfig(t, keys(&JWTAuthConfig{}))
		assert.Error(t, (&JWTCookieSessionAuthenticator{}).Init())
	})
}
