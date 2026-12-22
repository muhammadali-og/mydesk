package main

import (
	"errors"
	"strings"
	"unicode"
)

// Passwords that attackers try first. ID-only access means anyone who knows
// the ID may guess, so length alone is not enough (the same rules are in
// android/core WeakPassword.kt).

// commonPasswords are compared after undoing "pa55w0rd" style letters and
// cutting digits and symbols off both ends.
var commonPasswords = map[string]bool{
	"password": true, "passwords": true, "passwort": true, "mypassword": true, "passwordpassword": true,
	"passw": true, "pass": true, "letmein": true, "letmeinnow": true, "welcome": true, "welcometo": true,
	"admin": true, "administrator": true, "administrador": true, "root": true, "user": true, "guest": true,
	"login": true, "master": true, "changeme": true, "default": true, "secret": true, "iloveyou": true,
	"sunshine": true, "princess": true, "football": true, "baseball": true, "superman": true, "batman": true,
	"monkey": true, "dragon": true, "shadow": true, "michael": true, "trustno": true, "whatever": true,
	"computer": true, "internet": true, "windows": true, "microsoft": true, "samsung": true, "google": true,
	"facebook": true, "mydesk": true, "mydeskmydesk": true, "anydesk": true, "teamviewer": true, "remote": true,
	"remotedesktop": true, "unattended": true, "qwerty": true, "qwertyqwerty": true, "azerty": true, "qazwsx": true,
	"qazwsxedc": true, "zaqxsw": true, "asdf": true, "test": true, "testtest": true, "testing": true, "abcabcabc": true,
	"": true, // digits and symbols only
}

var errWeakPassword = errors.New("That password is one of the first an attacker tries. Use a few unrelated words, or mix words and numbers that mean nothing together.")

// weakPassword reports a password that guessing tools find at once: a common
// word with digits around it, a keyboard or number run, or too few different
// characters.
func weakPassword(pw string) bool {
	rs := []rune(strings.ToLower(pw))
	seen := map[rune]bool{}
	breaks := 0
	for i, r := range rs {
		seen[r] = true
		if i > 0 && !nextKey(rs[i-1], r) {
			breaks++
		}
	}
	if len(seen) < 5 || breaks <= 2 {
		return true
	}
	digitsOnly := strings.IndexFunc(pw, func(r rune) bool { return !unicode.IsDigit(r) }) < 0
	if digitsOnly {
		return len(rs) < 14 // phone numbers, dates
	}
	core := strings.TrimFunc(string(rs), func(r rune) bool { return !unicode.IsLetter(r) && !strings.ContainsRune("@$", r) })
	core = strings.NewReplacer("@", "a", "4", "a", "3", "e", "1", "i", "!", "i", "0", "o", "$", "s", "5", "s", "7", "t").Replace(core)
	core = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return r
		}
		return -1
	}, core)
	return commonPasswords[core]
}

// nextKey: b repeats a, follows it in the alphabet or number row, or sits
// next to it on the keyboard.
func nextKey(a, b rune) bool {
	if d := a - b; d >= -1 && d <= 1 {
		return true
	}
	for _, row := range []string{"qwertyuiop", "asdfghjkl", "zxcvbnm"} {
		i, j := strings.IndexRune(row, a), strings.IndexRune(row, b)
		if i >= 0 && j >= 0 && i-j >= -1 && i-j <= 1 {
			return true
		}
	}
	return false
}
