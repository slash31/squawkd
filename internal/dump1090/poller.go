package dump1090

import (
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"
)

// Aircraft as emitted by dump1090-mutability's aircraft.json.
// Only the fields we care about; unknown fields decode to nothing.
type Aircraft struct {
	Hex      string   `json:"hex"`
	Flight   string   `json:"flight,omitempty"`
	Squawk   string   `json:"squawk,omitempty"`
	Lat      *float64 `json:"lat,omitempty"`
	Lon      *float64 `json:"lon,omitempty"`
	Altitude *int     `json:"altitude,omitempty"`
	Speed    *int     `json:"speed,omitempty"`
	Track    *int     `json:"track,omitempty"`
	VertRate *int     `json:"vert_rate,omitempty"`
	Seen     float64  `json:"seen"`
	Messages int      `json:"messages"`
	RSSI     float64  `json:"rssi"`
}

type aircraftJSON struct {
	Now      float64    `json:"now"`
	Messages int        `json:"messages"`
	Aircraft []Aircraft `json:"aircraft"`
}

type Snapshot struct {
	Now      time.Time
	Aircraft []Aircraft
	Messages int
}

type Poller struct {
	path string
	tick time.Duration

	mu   sync.RWMutex
	last Snapshot
}

func NewPoller(path string, tick time.Duration) *Poller {
	return &Poller{path: path, tick: tick}
}

func (p *Poller) Run() {
	t := time.NewTicker(p.tick)
	defer t.Stop()
	for {
		p.readOnce()
		<-t.C
	}
}

func (p *Poller) readOnce() {
	b, err := os.ReadFile(p.path)
	if err != nil {
		return
	}
	var j aircraftJSON
	if err := json.Unmarshal(b, &j); err != nil {
		log.Printf("poller: decode: %v", err)
		return
	}
	snap := Snapshot{
		Now:      time.Unix(int64(j.Now), 0),
		Aircraft: j.Aircraft,
		Messages: j.Messages,
	}
	p.mu.Lock()
	p.last = snap
	p.mu.Unlock()
}

func (p *Poller) Latest() Snapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.last
}
