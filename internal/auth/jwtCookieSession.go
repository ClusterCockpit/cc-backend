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

	"github.com/ClusterCockpit/cc-backend/internal/config"
	cclog "github.com/ClusterCockpit/cc-lib/v2/ccLogger"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	"github.com/ClusterCockpit/cc-lib/v2/util"
	"github.com/golang-jwt/jwt/v5"
)

type JWTCookieSessionAuthenticator struct {
	publicKey           ed25519.PublicKey
	privateKey          ed25519.PrivateKey
	publicKeyCrossLogin ed25519.PublicKey // For accepting externally generated JWTs
}

var _ Authenticator = (*JWTCookieSessionAuthenticator)(nil)

func (ja *JWTCookieSessionAuthenticator) Init() error {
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
		return errors.New("JWT public/private key not configured: token based authentication will not work")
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

	// Look for external public keys
	pubKeyCrossLogin, err := util.SecretFromEnv(config.EnvCrossLoginJWTPublicKey, Keys.JwtConfig.CrossLoginPublicKey)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", config.EnvCrossLoginJWTPublicKey, err)
	}
	if pubKeyCrossLogin != "" {
		bytes, err := base64.StdEncoding.DecodeString(pubKeyCrossLogin)
		if err != nil {
			cclog.Warn("Could not decode cross login JWT public key")
			return err
		}
		ja.publicKeyCrossLogin = ed25519.PublicKey(bytes)
	} else {
		ja.publicKeyCrossLogin = nil
		cclog.Debugf("cross login JWT public key not configured ('cross-login-public-key' in config, %s, or its %s variant): cross login token based authentication will not work",
			config.EnvCrossLoginJWTPublicKey, util.EnvFileSuffix)
		return errors.New("cross login JWT public key not configured: cross login token based authentication will not work")
	}

	// Warn if other necessary settings are not configured
	if Keys.JwtConfig != nil {
		if Keys.JwtConfig.CookieName == "" {
			cclog.Info("cookieName for JWTs not configured (cross login via JWT cookie will fail)")
			return errors.New("cookieName for JWTs not configured (cross login via JWT cookie will fail)")
		}
		if !Keys.JwtConfig.ValidateUser {
			cclog.Info("forceJWTValidationViaDatabase not set to true: CC will accept users and roles defined in JWTs regardless of its own database!")
		}
		if err := resolveCookieIssuer(Keys.JwtConfig); err != nil {
			cclog.Warn(err.Error())
			return err
		}
		if Keys.JwtConfig.CookieIssuer == "" {
			cclog.Info("cookie-issuer for JWTs not configured (cross login via JWT cookie will fail)")
			return errors.New("cookie-issuer for JWTs not configured (cross login via JWT cookie will fail)")
		}
	} else {
		cclog.Warn("config for JWTs not configured (cross login via JWT cookie will fail)")
		return errors.New("config for JWTs not configured (cross login via JWT cookie will fail)")
	}

	cclog.Info("JWT Cookie Session authenticator successfully registered")
	return nil
}

// resolveCookieIssuer maps the deprecated trusted-issuer key onto
// cookie-issuer. Differing values are an error rather than a guess.
func resolveCookieIssuer(jc *JWTAuthConfig) error {
	if jc.TrustedIssuer == "" {
		return nil
	}

	switch jc.CookieIssuer {
	case "":
		cclog.Warn("jwts.trusted-issuer is deprecated: rename it to jwts.cookie-issuer")
		jc.CookieIssuer = jc.TrustedIssuer
	case jc.TrustedIssuer:
		cclog.Warn("jwts.trusted-issuer is deprecated and repeats jwts.cookie-issuer: remove it")
	default:
		return fmt.Errorf("jwts.trusted-issuer (%q) and jwts.cookie-issuer (%q) differ: set only cookie-issuer (cross login via JWT cookie disabled)",
			jc.TrustedIssuer, jc.CookieIssuer)
	}
	return nil
}

func (ja *JWTCookieSessionAuthenticator) CanLogin(
	user *schema.User,
	username string,
	rw http.ResponseWriter,
	r *http.Request,
) (*schema.User, bool) {
	// A submitted username is a password login. Leave it to LDAP/local: the
	// login loop stops at the first authenticator that fails, so a stale or
	// foreign JWT cookie would otherwise block password logins.
	if username != "" {
		return nil, false
	}

	jc := Keys.JwtConfig
	cookieName := ""
	if jc.CookieName != "" {
		cookieName = jc.CookieName
	}

	// Try to read the JWT cookie
	if cookieName != "" {
		jwtCookie, err := r.Cookie(cookieName)

		if err == nil && jwtCookie.Value != "" {
			return user, true
		}
	}

	return nil, false
}

func (ja *JWTCookieSessionAuthenticator) Login(
	user *schema.User,
	rw http.ResponseWriter,
	r *http.Request,
) (*schema.User, error) {
	jc := Keys.JwtConfig
	jwtCookie, err := r.Cookie(jc.CookieName)
	var rawtoken string

	if err == nil && jwtCookie.Value != "" {
		rawtoken = jwtCookie.Value
	}

	opts := []jwt.ParserOption{jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()})}

	unverified, _, perr := jwt.NewParser(opts...).ParseUnverified(rawtoken, jwt.MapClaims{})
	if perr != nil {
		cclog.Warnf("JWT cookie session: error while parsing unverified token: %s", perr.Error())
		return nil, perr
	}
	issuer, _ := unverified.Claims.(jwt.MapClaims)["iss"].(string)

	var key any
	switch issuer {
	case jc.CookieIssuer:
		// External token: if configured, it must name this instance as its
		// audience. 'exp' stays optional (checked when present), as the
		// external minters are not known to send it.
		key = ja.publicKeyCrossLogin
		if jc.CookieAudience != "" {
			opts = append(opts, jwt.WithAudience(jc.CookieAudience))
		}
	case "":
		key = ja.publicKey
	default:
		return nil, fmt.Errorf("JWT cookie session: untrusted issuer: %q", issuer)
	}

	token, err := jwt.NewParser(opts...).Parse(rawtoken, func(*jwt.Token) (any, error) { return key, nil })
	if err != nil {
		cclog.Warnf("JWT cookie session: error while parsing token: %s", err.Error())
		return nil, err
	}

	if !token.Valid {
		cclog.Warn("JWT cookie session: token claims are not valid")
		return nil, errors.New("JWT cookie session: token claims are not valid")
	}

	claims := token.Claims.(jwt.MapClaims)

	// Use shared helper to get user from JWT claims
	user, err = getUserFromJWT(claims, jc.ValidateUser, schema.AuthSession, schema.AuthViaToken)
	if err != nil {
		return nil, err
	}

	// Sync or update user if configured
	if !jc.ValidateUser && (jc.SyncUserOnLogin || jc.UpdateUserOnLogin) {
		handleTokenUser(user)
	}

	// (Ask browser to) Delete JWT cookie
	deletedCookie := &http.Cookie{
		Name:     jc.CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	}
	http.SetCookie(rw, deletedCookie)

	return user, nil
}
