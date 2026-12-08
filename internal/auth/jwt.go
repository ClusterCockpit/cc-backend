// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package auth

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ClusterCockpit/cc-backend/internal/config"
	cclog "github.com/ClusterCockpit/cc-lib/v2/ccLogger"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	"github.com/ClusterCockpit/cc-lib/v2/util"
	"github.com/golang-jwt/jwt/v5"
)

type JWTAuthConfig struct {
	// Specifies for how long a JWT token shall be valid
	// as a string parsable by time.ParseDuration().
	MaxAge string `json:"max-age"`

	// Specifies which cookie should be checked for a JWT token (if no authorization header is present)
	CookieName string `json:"cookie-name"`

	// Deny login for users not in database (but defined in JWT).
	// Ignore user roles defined in JWTs ('roles' claim), get them from db.
	ValidateUser bool `json:"validate-user"`

	// Deprecated: use CookieIssuer. Still accepted so that existing
	// configurations load; used as cookie-issuer when that key is unset.
	TrustedIssuer string `json:"trusted-issuer"`

	// Issuer ('iss' claim) of externally generated JWTs accepted by the cookie
	// session authenticator. Selects the cross-login public key; required for
	// cookie login.
	CookieIssuer string `json:"cookie-issuer"`

	// If set, externally generated cookie JWTs (iss == cookie-issuer) must list
	// this value in their 'aud' claim.
	CookieAudience string `json:"cookie-audience"`

	// If set, session login tokens (/jwt-login) must carry this 'iss' claim.
	SessionIssuer string `json:"session-issuer"`

	// If set, session login tokens (/jwt-login) must list this value in their
	// 'aud' claim.
	SessionAudience string `json:"session-audience"`

	// Should an non-existent user be added to the DB based on the information in the token
	SyncUserOnLogin bool `json:"sync-user-on-login"`

	// Should an existent user be updated in the DB based on the information in the token
	UpdateUserOnLogin bool `json:"update-user-on-login"`

	// Base64 encoded Ed25519 public key used to validate JWTs.
	// Overridden by the JWT_PUBLIC_KEY environment variable when set.
	PublicKey string `json:"public-key"`

	// Base64 encoded Ed25519 private key used to sign JWTs.
	// Overridden by the JWT_PRIVATE_KEY environment variable when set.
	PrivateKey string `json:"private-key"`

	// Base64 encoded Ed25519 public key for accepting externally generated JWTs.
	// Overridden by the CROSS_LOGIN_JWT_PUBLIC_KEY environment variable when set.
	CrossLoginPublicKey string `json:"cross-login-public-key"`

	// Base64 encoded HMAC (HS256/HS512) key for accepting externally generated
	// session login tokens.
	// Overridden by the CROSS_LOGIN_JWT_HS512_KEY environment variable when set.
	CrossLoginHS512Key string `json:"cross-login-hs512-key"`
}

type JWTAuthenticator struct {
	publicKey  ed25519.PublicKey
	privateKey ed25519.PrivateKey
}

func (ja *JWTAuthenticator) Init() error {
	pubKey, err := util.SecretFromEnv(config.EnvJWTPublicKey, Keys.JwtConfig.PublicKey)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", config.EnvJWTPublicKey, err)
	}
	privKey, err := util.SecretFromEnv(config.EnvJWTPrivateKey, Keys.JwtConfig.PrivateKey)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", config.EnvJWTPrivateKey, err)
	}
	if pubKey == "" || privKey == "" {
		cclog.Warnf("JWT public/private key not configured ('public-key'/'private-key' in config, %s/%s, or their %s variants): token based authentication will not work",
			config.EnvJWTPublicKey, config.EnvJWTPrivateKey, util.EnvFileSuffix)
	} else {
		bytes, err := base64.StdEncoding.DecodeString(pubKey)
		if err != nil {
			cclog.Warn("Could not decode JWT public key")
			return err
		}
		ja.publicKey = ed25519.PublicKey(bytes)
		bytes, err = base64.StdEncoding.DecodeString(privKey)
		if err != nil {
			cclog.Warn("Could not decode JWT private key")
			return err
		}
		ja.privateKey = ed25519.PrivateKey(bytes)
	}

	return nil
}

func (ja *JWTAuthenticator) AuthViaJWT(
	rw http.ResponseWriter,
	r *http.Request,
) (*schema.User, error) {
	rawtoken := r.Header.Get("X-Auth-Token")
	if rawtoken == "" {
		rawtoken = r.Header.Get("Authorization")
		rawtoken = strings.TrimPrefix(rawtoken, "Bearer ")
	}

	// there is no token
	if rawtoken == "" {
		return nil, nil
	}

	token, err := jwt.Parse(rawtoken, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodEdDSA {
			return nil, errors.New("JWT Auth: only Ed25519/EdDSA supported")
		}

		return ja.publicKey, nil
	})
	if err != nil {
		cclog.Warnf("JWT Auth: error while parsing token: %s", err.Error())
		return nil, err
	}
	if !token.Valid {
		cclog.Warn("JWT Auth: token claims are not valid")
		return nil, errors.New("JWT Auth: token claims are not valid")
	}

	// Token is valid, extract payload
	claims := token.Claims.(jwt.MapClaims)

	// Use shared helper to get user from JWT claims
	var user *schema.User
	user, err = getUserFromJWT(claims, Keys.JwtConfig.ValidateUser, schema.AuthToken, -1)
	if err != nil {
		return nil, err
	}

	// If not validating user, we only get roles from JWT (no projects for this auth method)
	if !Keys.JwtConfig.ValidateUser {
		user.Roles = extractRolesFromClaims(claims, false)
		user.Projects = nil // Standard JWT auth doesn't include projects
	}

	return user, nil
}

// ProvideJWT generates a new JWT that can be used for authentication
func (ja *JWTAuthenticator) ProvideJWT(user *schema.User) (string, error) {
	if ja.privateKey == nil {
		return "", fmt.Errorf("JWT private key not configured ('private-key' in config, %s, or its %s variant)",
			config.EnvJWTPrivateKey, util.EnvFileSuffix)
	}

	now := time.Now()
	claims := jwt.MapClaims{
		"sub":   user.Username,
		"roles": user.Roles,
		"iat":   now.Unix(),
	}
	if Keys.JwtConfig.MaxAge != "" {
		d, err := time.ParseDuration(Keys.JwtConfig.MaxAge)
		if err != nil {
			return "", errors.New("cannot parse max-age config key")
		}
		claims["exp"] = now.Add(d).Unix()
	}

	return jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(ja.privateKey)
}
