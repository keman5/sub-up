// Package events only accepts operator labels and predefined event codes.
// Never send response bodies, commands, environment variables or credentials.
package events

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"
)

var Version = "dev"

type Event struct {
	ID, Source, Version, Code, Subject string
	UTC                                time.Time
}

type Reporter struct {
	source string
	queue  chan []byte
}

func New(source string) *Reporter {
	r := &Reporter{source: source}
	dest := os.Getenv("ALERT_WEBHOOK")
	if dest == "" {
		log.Print("ALERT_WEBHOOK unset: local logs only")
		return r
	}
	u, err := url.Parse(dest)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		log.Fatal("invalid HTTPS alert destination")
	}
	r.queue = make(chan []byte, 128)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		for data := range r.queue {
			for attempt := 1; attempt <= 3; attempt++ {
				if send(client, dest, data) == nil {
					break
				}
				log.Printf("webhook failed, attempt %d/3", attempt)
				time.Sleep(time.Duration(attempt) * time.Second)
			}
		}
	}()
	return r
}

func send(client *http.Client, dest string, data []byte) error {
	req, err := http.NewRequest("POST", dest, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token := os.Getenv("ALERT_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New("webhook rejected event")
	}
	return nil
}

func (r *Reporter) Emit(code, subject string) {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		log.Print("event ID unavailable")
	}
	data, _ := json.Marshal(Event{hex.EncodeToString(id[:]), r.source, Version, code, subject, time.Now().UTC()})
	log.Print(string(data))
	if r.queue != nil {
		select {
		case r.queue <- data:
		default:
			log.Print("webhook queue full: local event only")
		}
	}
}
