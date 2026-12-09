// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package auth

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ClusterCockpit/cc-backend/internal/config"
	cclog "github.com/ClusterCockpit/cc-lib/v2/ccLogger"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	"github.com/ClusterCockpit/cc-lib/v2/util"
	"github.com/golang-jwt/jwt/v5"
)

type JWTSessionAuthenticator struct {
	loginTokenKey []byte // HS256 key
}

var _ Authenticator = (*JWTSessionAuthenticator)(nil)

func (ja *JWTSessionAuthenticator) Init() error {
	pubKey, err := util.SecretFromEnv(config.EnvCrossLoginJWTHS512Key, Keys.JwtConfig.CrossLoginHS512Key)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", config.EnvCrossLoginJWTHS512Key, err)
	}
	if pubKey == "" {
		// Without a configured key the HMAC verification below would run against
		// an empty key, which lets anyone forge a valid token. Refuse to register
		// the authenticator in that case so JWT session login is simply disabled.
		return fmt.Errorf("cross login HS512 key not configured ('cross-login-hs512-key' in config, %s, or its %s variant): JWT session login disabled",
			config.EnvCrossLoginJWTHS512Key, util.EnvFileSuffix)
	}

	bytes, err := base64.StdEncoding.DecodeString(pubKey)
	if err != nil {
		cclog.Warn("Could not decode cross login JWT HS512 key")
		return err
	}
	ja.loginTokenKey = bytes

	checks := []string{"exp required"}
	if iss := Keys.JwtConfig.SessionIssuer; iss != "" {
		checks = append(checks, fmt.Sprintf("iss=%q", iss))
	}
	if aud := Keys.JwtConfig.SessionAudience; aud != "" {
		checks = append(checks, fmt.Sprintf("aud=%q", aud))
	}
	cclog.Infof("JWT Session authenticator successfully registered (claim checks: %s)", strings.Join(checks, ", "))
	return nil
}

// parserOptions returns the claim checks for session login tokens: an HMAC
// signature, a mandatory 'exp', and 'iss'/'aud' when configured. golang-jwt
// also requires the 'iss'/'aud' claim to be present once a value is expected.
func (ja *JWTSessionAuthenticator) parserOptions() []jwt.ParserOption {
	opts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg(), jwt.SigningMethodHS512.Alg()}),
		jwt.WithExpirationRequired(),
	}
	if iss := Keys.JwtConfig.SessionIssuer; iss != "" {
		opts = append(opts, jwt.WithIssuer(iss))
	}
	if aud := Keys.JwtConfig.SessionAudience; aud != "" {
		opts = append(opts, jwt.WithAudience(aud))
	}
	return opts
}

func (ja *JWTSessionAuthenticator) CanLogin(
	user *schema.User,
	username string,
	rw http.ResponseWriter,
	r *http.Request,
) (*schema.User, bool) {
	return user, r.Header.Get("Authorization") != "" ||
		r.URL.Query().Get("login-token") != ""
}

func (ja *JWTSessionAuthenticator) Login(
	user *schema.User,
	rw http.ResponseWriter,
	r *http.Request,
) (*schema.User, error) {
	rawtoken := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if rawtoken == "" {
		rawtoken = r.URL.Query().Get("login-token")
	}

	// The signing method is restricted to HS256/HS512 by parserOptions().
	token, err := jwt.NewParser(ja.parserOptions()...).Parse(rawtoken, func(t *jwt.Token) (any, error) {
		// Defense in depth: an empty key would verify any HMAC signature.
		// Init() already refuses to register without a key, so this should
		// never trigger, but guard explicitly rather than trust the chain.
		if len(ja.loginTokenKey) == 0 {
			return nil, errors.New("JWT Session: HS login key not configured")
		}
		return ja.loginTokenKey, nil
	})
	if err != nil {
		cclog.Warnf("JWT Session: error while parsing token: %s", err.Error())
		return nil, err
	}

	if !token.Valid {
		cclog.Warn("JWT Session: token claims are not valid")
		return nil, errors.New("JWT Session: token claims are not valid")
	}

	claims := token.Claims.(jwt.MapClaims)

	// Use shared helper to get user from JWT claims
	user, err = getUserFromJWT(claims, Keys.JwtConfig.ValidateUser, schema.AuthSession, schema.AuthViaToken)
	if err != nil {
		return nil, err
	}

	// Sync or update user if configured
	if !Keys.JwtConfig.ValidateUser && (Keys.JwtConfig.SyncUserOnLogin || Keys.JwtConfig.UpdateUserOnLogin) {
		handleTokenUser(user)
	}

	return user, nil
}
