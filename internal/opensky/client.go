package opensky

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Client queries OpenSky Network's REST API using OAuth2 client
// credentials to find recently observed flights for an aircraft hex.
//
// Useful as a fallback when adsbdb has no route or only stale data:
// adsbdb returns the "typical" route for a callsign (possibly days stale),
// while OpenSky returns actual recently-observed takeoff/landing airports.
//
// Docs:
//   API:    https://openskynetwork.github.io/opensky-api/rest.html
//   OAuth:  https://openskynetwork.github.io/opensky-api/auth.html
//   Create API clients at https://opensky-network.org/my-opensky/account
type Client struct {
	clientID     string
	clientSecret string
	userAgent    string
	client       *http.Client

	tokenMu     sync.Mutex
	accessToken string
	tokenExp    time.Time
}

const openSkyTokenURL = "https://auth.opensky-network.org/auth/realms/opensky-network/protocol/openid-connect/token"

func NewClient(clientID, clientSecret, ua string) *Client {
	return &Client{
		clientID:     clientID,
		clientSecret: clientSecret,
		userAgent:    ua,
		client:       &http.Client{Timeout: 12 * time.Second},
	}
}

func (o *Client) Enabled() bool {
	return o.clientID != "" && o.clientSecret != ""
}

type tokenResp struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	TokenType   string `json:"token_type"`
}

// token returns a cached or freshly issued bearer token.
func (o *Client) token() (string, error) {
	o.tokenMu.Lock()
	defer o.tokenMu.Unlock()
	if o.accessToken != "" && time.Until(o.tokenExp) > 30*time.Second {
		return o.accessToken, nil
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", o.clientID)
	form.Set("client_secret", o.clientSecret)

	req, _ := http.NewRequest("POST", openSkyTokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", o.userAgent)

	resp, err := o.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("opensky token: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var t tokenResp
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return "", err
	}
	o.accessToken = t.AccessToken
	o.tokenExp = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	return o.accessToken, nil
}

type openSkyFlight struct {
	ICAO24              string `json:"icao24"`
	FirstSeen           int64  `json:"firstSeen"`
	LastSeen            int64  `json:"lastSeen"`
	EstDepartureAirport string `json:"estDepartureAirport"`
	EstArrivalAirport   string `json:"estArrivalAirport"`
	Callsign            string `json:"callsign"`
}

// RecentFlight returns the most recent flight observed for the given hex in
// the last `lookback` window. Returns (depICAO, arrICAO, firstSeen) or empty
// strings if nothing usable was found.
func (o *Client) RecentFlight(hex string, lookback time.Duration) (dep, arr string, ts time.Time, err error) {
	if !o.Enabled() {
		return "", "", time.Time{}, nil
	}
	tok, err := o.token()
	if err != nil {
		return "", "", time.Time{}, err
	}
	end := time.Now().Unix()
	begin := time.Now().Add(-lookback).Unix()
	api := fmt.Sprintf("https://opensky-network.org/api/flights/aircraft?icao24=%s&begin=%d&end=%d",
		strings.ToLower(hex), begin, end)

	req, _ := http.NewRequest("GET", api, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", o.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := o.client.Do(req)
	if err != nil {
		return "", "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return "", "", time.Time{}, nil // no flights in window
	}
	if resp.StatusCode == 401 {
		// Token rejected; force refresh next call.
		o.tokenMu.Lock()
		o.accessToken = ""
		o.tokenMu.Unlock()
		return "", "", time.Time{}, fmt.Errorf("opensky: 401 unauthorized")
	}
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, resp.Body)
		return "", "", time.Time{}, fmt.Errorf("opensky: status %d", resp.StatusCode)
	}

	var flights []openSkyFlight
	if err := json.NewDecoder(resp.Body).Decode(&flights); err != nil {
		return "", "", time.Time{}, err
	}
	if len(flights) == 0 {
		return "", "", time.Time{}, nil
	}
	// Return the most recent flight with both endpoints known.
	for i := len(flights) - 1; i >= 0; i-- {
		f := flights[i]
		if f.EstDepartureAirport != "" && f.EstArrivalAirport != "" {
			return f.EstDepartureAirport, f.EstArrivalAirport, time.Unix(f.FirstSeen, 0), nil
		}
	}
	f := flights[len(flights)-1]
	return f.EstDepartureAirport, f.EstArrivalAirport, time.Unix(f.FirstSeen, 0), nil
}
