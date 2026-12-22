package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

/* ---------- Random codes, tokens and IDs ---------- */

// No 0, O, 1, I or L, which are easy to mix up on paper. 31 characters, so 12 of them give about 59 bits.
const codeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// randomCode looks like "K7RM-29XF-HQ4T".
func randomCode() string {
	var b strings.Builder
	for n := 0; n < 12; {
		var one [1]byte
		rand.Read(one[:])
		if int(one[0]) >= 256-256%len(codeAlphabet) {
			continue // Would make some characters more likely than others.
		}
		if n == 4 || n == 8 {
			b.WriteByte('-')
		}
		b.WriteByte(codeAlphabet[int(one[0])%len(codeAlphabet)])
		n++
	}
	return b.String()
}

// cleanCode accepts codes typed in lowercase or without dashes.
func cleanCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, strings.ToUpper(strings.TrimSpace(code)))
}

func randomToken() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80 // UUID version 4
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// hashSecret is for codes and tokens only. They are random and long, so a fast hash is safe. Passwords are not.
func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

/* ---------- Passwords ---------- */

const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 4
	minPassword  = 10
	maxPassword  = 200
)

var errPassword = bad("password", "", fmt.Sprintf("the password must have %d to %d characters", minPassword, maxPassword))

// passwordSlots limits how many passwords are checked at once, because each check uses 64 MB on purpose.
var passwordSlots = make(chan struct{}, 4)

func argon(ctx context.Context, password string, salt []byte, time, memory uint32, threads uint8) ([]byte, error) {
	select {
	case passwordSlots <- struct{}{}:
		defer func() { <-passwordSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return argon2.IDKey([]byte(password), salt, time, memory, threads, 32), nil
}

func checkPasswordRules(password string) error {
	if n := utf8.RuneCountInString(password); n < minPassword || n > maxPassword {
		return errPassword
	}
	return nil
}

func hashPassword(ctx context.Context, password string) (string, error) {
	salt := make([]byte, 16)
	rand.Read(salt)
	key, err := argon(ctx, password, salt, argonTime, argonMemory, argonThreads)
	if err != nil {
		return "", err
	}
	b64 := base64.RawStdEncoding.EncodeToString
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads, b64(salt), b64(key)), nil
}

// checkPassword takes equally long when there is no hash, so answers don't reveal which usernames exist.
func checkPassword(ctx context.Context, hash, password string) (bool, error) {
	if len(password) > 4*maxPassword {
		password = "" // Can't be right. Not worth hashing.
	}
	if hash == "" {
		_, err := argon(ctx, password, make([]byte, 16), argonTime, argonMemory, argonThreads)
		return false, err
	}
	parts := strings.Split(hash, "$")
	var memory, time uint32
	var threads uint8
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errors.New("unknown password hash")
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return false, err
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, err
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, err
	}
	got, err := argon(ctx, password, salt, time, memory, threads)
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1, err
}
