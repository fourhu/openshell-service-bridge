package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	checksPath = "/api/checks/execute"
	maxBody    = 64 << 10
)

type checksPolicy struct {
	PublisherVerified bool                       `json:"publisherVerified"`
	Namespace         string                     `json:"namespace"`
	Service           string                     `json:"service"`
	ClientURI         string                     `json:"clientURI"`
	Targets           map[string]map[string]task `json:"targets"`
}

type task struct {
	Query     string `json:"query"`
	Scheduled bool   `json:"scheduled"`
	Model     string `json:"model"`
}

var (
	operatorURI = regexp.MustCompile(`^spiffe://([a-z0-9.-]+)/ns/([a-z0-9-]+)/sa/([a-z0-9-]+)$`)
	child       = regexp.MustCompile(`^(.+)-([0-9]{8}-[0-9]{6})-[a-f0-9]{6}$`)
)

func validPart(s string) bool {
	return label.MatchString(s) && !strings.Contains(s, "--")
}

func (p checksPolicy) validate() error {
	if !p.PublisherVerified {
		return errors.New("checks requires externally verified publisher ownership")
	}
	id := operatorURI.FindStringSubmatch(p.ClientURI)
	if !label.MatchString(p.Namespace) || !label.MatchString(p.Service) || len(p.Targets) == 0 ||
		id == nil || !validDomain(id[1]) || id[2] != p.Namespace || !label.MatchString(id[3]) {
		return errors.New("invalid checks namespace, service, operator URI or targets")
	}
	for alias, tasks := range p.Targets {
		if !validPart(alias) || len(tasks) == 0 {
			return errors.New("invalid checks sandbox or empty task list")
		}
		for name, t := range tasks {
			length := len(alias + "--" + name)
			if t.Scheduled {
				length += len("-20060102-150405-abcdef")
			}
			if !validPart(name) || child.MatchString(name) || length > 63 || strings.TrimSpace(t.Query) == "" ||
				strings.ContainsRune(t.Query+t.Model, utf8.RuneError) {
				return errors.New("invalid checks task or query")
			}
		}
	}
	return nil
}

// Read only scalar fields and the empty destinations array. Token comparisons
// are case sensitive and happen after unescaping, including for duplicate keys.
func parseCheck(body []byte) (map[string]string, bool) {
	if len(body) > maxBody || !utf8.Valid(body) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := map[string]string{}
	for d.More() {
		k, err := d.Token()
		key, ok := k.(string)
		if _, seen := fields[key]; err != nil || !ok || seen {
			return nil, false
		}
		v, err := d.Token()
		if err != nil {
			return nil, false
		}
		switch key {
		case "destinations":
			if end, err := d.Token(); v != json.Delim('[') || err != nil || end != json.Delim(']') {
				return nil, false
			}
			fields[key] = "[]"
		case "timeout":
			n, ok := v.(json.Number)
			seconds, err := n.Int64()
			if !ok || err != nil || seconds < 1 || seconds > 180 {
				return nil, false
			}
			fields[key] = n.String()
		case "name", "namespace", "query", "mode", "model":
			s, ok := v.(string)
			if !ok || s == "" || strings.ContainsRune(s, utf8.RuneError) {
				return nil, false
			}
			fields[key] = s
		default:
			return nil, false
		}
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	_, err := d.Token()
	return fields, err == io.EOF && fields["destinations"] == "[]" && fields["timeout"] != "" && fields["mode"] == "monitor"
}

func (p checksPolicy) authorize(body []byte) (string, bool) {
	f, ok := parseCheck(body)
	if !ok || f["namespace"] != p.Namespace {
		return "", false
	}
	ns, cr, ok := strings.Cut(f["name"], "/")
	if !ok || ns != p.Namespace || !label.MatchString(cr) {
		return "", false
	}
	alias, name, ok := strings.Cut(cr, "--")
	if !ok || !validPart(alias) || !validPart(name) {
		return "", false
	}
	suffix := child.FindStringSubmatch(name)
	if suffix != nil {
		if _, err := time.Parse("20060102-150405", suffix[2]); err != nil {
			return "", false
		}
		name = suffix[1]
	}
	t, ok := p.Targets[alias][name]
	return alias, ok && t.Scheduled == (suffix != nil) && t.Query == f["query"] && t.Model == f["model"]
}
