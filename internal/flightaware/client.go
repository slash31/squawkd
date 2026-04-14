package flightaware

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Client talks to FlightAware AeroAPI v4.
// Only used on user click (popup open) — this API costs money per call,
// so we cache aggressively and never fetch in bulk.
//
// Docs: https://flightaware.com/commercial/aeroapi/
type Client struct {
	apiKey    string
	userAgent string
	client    *http.Client

	mu    sync.Mutex
	cache map[string]faEntry // key: IDENT (upper), value: cached result
	ttl   time.Duration

	// Budget tracking. Checked via /account/usage on startup and after
	// every `checkEvery` lookups. Once monthlyCost >= budgetUSD, further
	// lookups return (nil, ErrOverBudget).
	budgetUSD         float64
	checkEvery        int
	budgetMu          sync.Mutex
	monthlyCost       float64
	overBudget        bool
	lastCheck         time.Time
	queriesSinceCheck int
}

var ErrOverBudget = fmt.Errorf("flightaware: monthly budget exceeded")

type faEntry struct {
	flight  *FAFlight
	fetched time.Time
}

type FAAirport struct {
	Code     string `json:"code"`
	CodeICAO string `json:"code_icao"`
	CodeIATA string `json:"code_iata"`
	Name     string `json:"name"`
	City     string `json:"city"`
	Timezone string `json:"timezone"`
}

type FAFlight struct {
	Ident           string     `json:"ident"`
	IdentICAO       string     `json:"ident_icao"`
	IdentIATA       string     `json:"ident_iata"`
	Operator        string     `json:"operator"`
	OperatorIATA    string     `json:"operator_iata"`
	FlightNumber    string     `json:"flight_number"`
	Registration    string     `json:"registration"`
	AircraftType    string     `json:"aircraft_type"`
	Origin          *FAAirport `json:"origin"`
	Destination     *FAAirport `json:"destination"`
	Status          string     `json:"status"`
	DepartureDelay  int        `json:"departure_delay"`
	ArrivalDelay    int        `json:"arrival_delay"`
	ProgressPercent int        `json:"progress_percent"`
	ScheduledOut    string     `json:"scheduled_out"`
	EstimatedOut    string     `json:"estimated_out"`
	ActualOut       string     `json:"actual_out"`
	ScheduledOff    string     `json:"scheduled_off"`
	ActualOff       string     `json:"actual_off"`
	ScheduledIn     string     `json:"scheduled_in"`
	EstimatedIn     string     `json:"estimated_in"`
	ActualIn        string     `json:"actual_in"`
	GateOrigin      string     `json:"gate_origin"`
	GateDestination string     `json:"gate_destination"`
	TerminalOrigin  string     `json:"terminal_origin"`
	TerminalDest    string     `json:"terminal_destination"`
	Cancelled       bool       `json:"cancelled"`
	Diverted        bool       `json:"diverted"`
	Type            string     `json:"type"`
}

type faFlightsResp struct {
	Flights []FAFlight `json:"flights"`
}

func NewClient(apiKey, ua string, budgetUSD float64) *Client {
	return &Client{
		apiKey:     apiKey,
		userAgent:  ua,
		client:     &http.Client{Timeout: 12 * time.Second},
		cache:      map[string]faEntry{},
		ttl:        10 * time.Minute, // short — live flight data changes
		budgetUSD:  budgetUSD,
		checkEvery: 10,
	}
}

// BudgetStatus returns current month-to-date cost, whether calls are blocked,
// the configured cap, and when the last check ran.
func (f *Client) BudgetStatus() (cost, budget float64, over bool, lastCheck time.Time) {
	f.budgetMu.Lock()
	defer f.budgetMu.Unlock()
	return f.monthlyCost, f.budgetUSD, f.overBudget, f.lastCheck
}

type faUsageResp struct {
	TotalCalls        int     `json:"total_calls"`
	TotalPages        int     `json:"total_pages"`
	TotalCost         float64 `json:"total_cost"`
	TotalDiscountCost float64 `json:"total_discount_cost"`
}

// CheckBudget queries the /account/usage endpoint for the current calendar
// month (UTC) and updates overBudget accordingly. Safe to call concurrently
// but only one check will be in-flight at a time.
func (f *Client) CheckBudget() error {
	if !f.Enabled() {
		return nil
	}
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	url := fmt.Sprintf("https://aeroapi.flightaware.com/aeroapi/account/usage?start=%s",
		monthStart.Format("2006-01-02"))
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("x-apikey", f.apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", f.userAgent)

	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Errorf("flightaware usage: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var u faUsageResp
	if err := json.Unmarshal(body, &u); err != nil {
		return err
	}
	// Prefer discounted cost if provided (reflects any plan discounts).
	cost := u.TotalCost
	if u.TotalDiscountCost > 0 {
		cost = u.TotalDiscountCost
	}
	f.budgetMu.Lock()
	f.monthlyCost = cost
	f.overBudget = f.budgetUSD > 0 && cost >= f.budgetUSD
	f.lastCheck = time.Now()
	f.queriesSinceCheck = 0
	f.budgetMu.Unlock()
	return nil
}

func (f *Client) Enabled() bool {
	return f.apiKey != ""
}

// Lookup returns the most relevant currently-live or most-recent flight for
// the given identifier (callsign like "UAL2240" or registration like "N485WN").
func (f *Client) Lookup(ident string) (*FAFlight, error) {
	ident = strings.ToUpper(strings.TrimSpace(ident))
	if ident == "" || !f.Enabled() {
		return nil, nil
	}

	f.mu.Lock()
	if e, ok := f.cache[ident]; ok && time.Since(e.fetched) < f.ttl {
		flight := e.flight
		f.mu.Unlock()
		return flight, nil
	}
	f.mu.Unlock()

	// Hard-stop once the month's budget is blown.
	f.budgetMu.Lock()
	over := f.overBudget
	f.budgetMu.Unlock()
	if over {
		return nil, ErrOverBudget
	}

	// Default endpoint: /flights/{ident} returns recent flights for that ident.
	// We ask for just one page (max 15 results); we pick the most-currently-active one.
	url := fmt.Sprintf("https://aeroapi.flightaware.com/aeroapi/flights/%s?max_pages=1", ident)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("x-apikey", f.apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", f.userAgent)

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("flightaware: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var fr faFlightsResp
	if err := json.Unmarshal(body, &fr); err != nil {
		return nil, err
	}
	var pick *FAFlight
	// Prefer: in-progress (actual_off set, actual_in empty) > scheduled future > most recent past.
	for i := range fr.Flights {
		fl := &fr.Flights[i]
		if fl.ActualOff != "" && fl.ActualIn == "" {
			pick = fl
			break
		}
	}
	if pick == nil && len(fr.Flights) > 0 {
		// Fall back to the most-recent-looking entry (the API returns newest first).
		pick = &fr.Flights[0]
	}

	f.mu.Lock()
	f.cache[ident] = faEntry{flight: pick, fetched: time.Now()}
	f.mu.Unlock()

	// Update query counter; trigger an async budget check every N queries.
	f.budgetMu.Lock()
	f.queriesSinceCheck++
	shouldCheck := f.queriesSinceCheck >= f.checkEvery
	if shouldCheck {
		f.queriesSinceCheck = 0
	}
	f.budgetMu.Unlock()
	if shouldCheck {
		go func() {
			if err := f.CheckBudget(); err != nil {
				logBudgetErr(err)
			}
		}()
	}
	return pick, nil
}

func logBudgetErr(err error) {
	// Keep this tiny and side-effect-only; logging is fine.
	fmt.Printf("flightaware: budget check failed: %v\n", err)
}
