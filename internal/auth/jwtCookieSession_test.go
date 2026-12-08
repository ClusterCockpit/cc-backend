// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.
package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

const testCookieName = "cc-jwt"

func cookieLoginRequest(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/jwt-login", nil)
	r.AddCookie(&http.Cookie{Name: testCookieName, Value: token})
	return r
}

func TestJWTCookieSessionLoginMalformedCookie(t *testing.T) {
	setJwtConfig(t, &JWTAuthConfig{
		CookieName:    testCookieName,
		TrustedIssuer: "https://portal.example.com/",
	})
	ja := &JWTCookieSessionAuthenticator{}

	assert.NotPanics(t, func() {
		user, err := ja.Login(nil, httptest.NewRecorder(), cookieLoginRequest("not-a-jwt"))
		assert.Error(t, err)
		assert.Nil(t, user)
	})
}
