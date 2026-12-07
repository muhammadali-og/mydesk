package main

// Trusted devices of the Windows service from the command line (B3b):
//
//	mydesk -machine -trusted | -untrust <key or device ID> | -untrust-all |
//	        -trust on|off | -trust-remember on|off | -trust-remember-days 7|30|90|0
//
// An administrator runs these; they change the machine config, which the
// running service picks up within a few seconds.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// trustCLI holds the trust flags given on the command line.
type trustCLI struct {
	list         bool   // -trusted
	untrust      string // -untrust
	untrustAll   bool   // -untrust-all
	trust        string // -trust on|off
	remember     string // -trust-remember on|off
	rememberDays string // -trust-remember-days 7|30|90|0
}

func (o trustCLI) any() bool {
	return o.list || o.untrust != "" || o.untrustAll || o.trust != "" || o.remember != "" || o.rememberDays != ""
}

// checkPasswordCombo refuses trust flags next to -password/-set-password,
// which exit right after setting the password (the flags would be ignored).
func (o trustCLI) checkPasswordCombo(password bool) error {
	if password && o.any() {
		return errors.New("-password / -set-password can't be combined with -trusted, -untrust, -untrust-all, " +
			"-trust or -trust-remember(-days): run them separately")
	}
	return nil
}

func parseOnOff(flag, v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, fmt.Errorf("-%s takes on or off", flag)
}

// applyTrustCLI applies the flags to c (validating all of them first) and
// returns what to print and whether c changed and must be saved. The list
// comes last, so it shows the result of the other flags.
func applyTrustCLI(c *Config, o trustCLI, now time.Time) (out string, changed bool, err error) {
	var trustOn, rememberOn bool
	if o.trust != "" {
		if trustOn, err = parseOnOff("trust", o.trust); err != nil {
			return "", false, err
		}
	}
	if o.remember != "" {
		if rememberOn, err = parseOnOff("trust-remember", o.remember); err != nil {
			return "", false, err
		}
	}
	days := 0
	if o.rememberDays != "" {
		d, perr := strconv.Atoi(strings.TrimSpace(o.rememberDays))
		if perr != nil || !validRememberDays(d) {
			return "", false, errors.New("-trust-remember-days takes 7, 30, 90 or 0 (no expiry)")
		}
		days = d
	}
	if o.untrust != "" && o.untrustAll {
		return "", false, errors.New("use either -untrust or -untrust-all")
	}

	var b strings.Builder
	list := liveTrusted(c.Trusted, now.Unix())
	if len(list) != len(c.Trusted) {
		changed = true // expired entries go
	}
	switch {
	case o.untrustAll:
		fmt.Fprintf(&b, "Removed %d trusted device(s).\n", len(list))
		list, changed = nil, true
	case o.untrust != "":
		match, err := untrustMatcher(o.untrust)
		if err != nil {
			return "", false, err
		}
		kept := withoutTrusted(list, match)
		if len(kept) == len(list) {
			return "", false, fmt.Errorf("no trusted device with key or device ID %q (see -trusted)", o.untrust)
		}
		fmt.Fprintf(&b, "Removed %d trusted device(s).\n", len(list)-len(kept))
		list, changed = kept, true
	}
	if changed {
		c.Trusted = list
	}
	if o.trust != "" {
		c.TrustOff, changed = !trustOn, true
		fmt.Fprintf(&b, "Trusted devices: %s.\n", onOff(trustOn))
	}
	if o.remember != "" {
		c.TrustRemember, changed = rememberOn, true
		fmt.Fprintf(&b, "Remember devices at password sign-in: %s.\n", onOff(rememberOn))
	}
	if o.rememberDays != "" {
		d := days // a new pointer: configs are shared copies
		c.TrustRememberDays, changed = &d, true
		fmt.Fprintf(&b, "Remembered devices stay trusted for: %s.\n", daysText(days))
	}
	if o.list {
		writeTrustedList(&b, c, now)
	}
	return b.String(), changed, nil
}

// untrustMatcher accepts a key as -trusted shows it (16 hex characters) or a
// 10-digit device ID (spaces allowed, as the prompt shows it).
func untrustMatcher(arg string) (func(trustedDevice) bool, error) {
	v := strings.ToLower(strings.TrimSpace(arg))
	if trustKeyRe.MatchString(v) {
		return func(d trustedDevice) bool { return trustKey(d.Pub) == v }, nil
	}
	id := strings.NewReplacer(" ", "", "-", "").Replace(v)
	if len(id) == 10 && strings.Trim(id, "0123456789") == "" {
		return func(d trustedDevice) bool { return d.ID == id }, nil
	}
	return nil, errors.New("-untrust takes a key from -trusted (16 characters) or a 10-digit device ID")
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func daysText(d int) string {
	if d == 0 {
		return "no expiry"
	}
	return strconv.Itoa(d) + " days"
}

func writeTrustedList(b *strings.Builder, c *Config, now time.Time) {
	remember := "off"
	if c.TrustRemember {
		remember = "on, " + daysText(c.rememberDays())
	}
	fmt.Fprintf(b, "Trusted devices: %s. Remember at password sign-in: %s.\n", onOff(!c.TrustOff), remember)
	list := liveTrusted(c.Trusted, now.Unix())
	if len(list) == 0 {
		b.WriteString("No trusted devices.\n")
		return
	}
	stamp := func(t int64, zero string) string {
		if t == 0 {
			return zero
		}
		return time.Unix(t, 0).Format("2006-01-02 15:04")
	}
	tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tDEVICE ID\tNAME\tUNTIL\tVIA\tLAST USED")
	for _, d := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", trustKey(d.Pub), formatID(d.ID), d.Name,
			stamp(d.Until, "no expiry"), d.Via, stamp(d.LastUsed, "never"))
	}
	tw.Flush()
}
