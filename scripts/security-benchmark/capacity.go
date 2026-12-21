package main

// Each shard owns an equal mix of real devices. Device state, private keys and
// sessions stay in memory, including across successive capacity test levels.
import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"

	"nexus-core/secureaccess"
)

type capacityCommand struct {
	Op        string
	Devices   int
	Sequence  int
	ServerPID int
	Profile   secureaccess.Profile
}

type shard struct {
	devices   []*device
	connected int
}

func runCapacity() {
	if !cfg.Secure || !cfg.Compact || cfg.Shards < 1 || cfg.Shard < 0 || cfg.Shard >= cfg.Shards {
		log.Fatal("invalid secure capacity configuration")
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var s shard
	for {
		var c capacityCommand
		if err := in.Decode(&c); err == io.EOF {
			return
		} else {
			check(err)
		}
		var result any
		switch c.Op {
		case "profile":
			checkProduct()
			result = profile
		case "prepare":
			profile = c.Profile
			result = s.prepare(c.Devices)
		case "wave":
			result = waveFor(s.devices[:s.connected], "heartbeat")
		case "soak":
			result = s.mixed(c.Sequence)
		case "reconnect":
			cfg.ServerPID = c.ServerPID
			httpClient.CloseIdleConnections()
			result = waveFor(s.devices[:s.connected], "reconnect")
		case "count":
			result = capacitySeats(c.Devices)
		default:
			log.Fatal("invalid capacity command")
		}
		check(out.Encode(result))
	}
}

func checkProduct() {
	var product struct{ ID uint }
	check(json.Unmarshal(admin("/products", Map{"name": "capacity"}), &product))
	if product.ID != 1 {
		log.Fatal("fresh fixture DB required")
	}
	admin("/products/versions", Map{"product_id": 1, "version_code": "1.0.0", "release_method": 0})
	setupSecure(product.ID)
}

func waveFor(ds []*device, op string) Map {
	jobs := make([]job, len(ds))
	for i, d := range ds {
		action := op
		if op == "register" && d.protocol != "https" && (d.index/3)%2 == 0 {
			action = "activate"
		}
		jobs[i] = job{d: d, op: action}
	}
	return phase(op, [][]job{jobs})
}

// Sequence zero establishes seats. Subsequent waves submit one independent
// administrative renewal per twenty heartbeats, rotating the cohort each time.
func (s *shard) mixed(sequence int) Map {
	jobs := make([]job, 0, s.connected+s.connected/20)
	for _, d := range s.devices[:s.connected] {
		if sequence > 0 && (d.index+sequence)%20 == 0 {
			jobs = append(jobs, job{d: d, op: "renew", renewID: fmt.Sprintf("r-%d-%d", sequence, d.index)})
		}
		jobs = append(jobs, job{d: d, op: "heartbeat"})
	}
	return phase("mixed", [][]job{jobs})
}

func (s *shard) prepare(total int) Map {
	// Assign a whole HTTPS/WSS/MQTT triplet to each shard in turn.
	n := 3 * ((total/3 + cfg.Shards - 1 - cfg.Shard) / cfg.Shards)
	// The 10,000-device soak also needs a partial final triplet.
	if (total/3)%cfg.Shards == cfg.Shard {
		n += total % 3
	}
	if total <= 0 || total > cfg.Devices || n == 0 {
		log.Fatal("invalid device count")
	}
	for s.connected > n {
		s.connected--
		d := s.devices[s.connected]
		d.close()
		d.ws, d.broker = nil, nil
	}
	prev := len(s.devices)
	for len(s.devices) < n {
		amount := min(n-len(s.devices), 200)
		var batch []grant
		check(json.Unmarshal(admin("/licenses/batch", Map{"product_id": 1, "count": amount, "max_nodes": 1, "max_concurrent": 1, "validity_hours": 720, "feature_mask": "tier.pro"}), &batch))
		if len(batch) != amount {
			log.Fatal("unexpected number of licenses")
		}
		for _, g := range batch {
			j := len(s.devices)
			idx := (j/3*cfg.Shards+cfg.Shard)*3 + j%3
			d := &device{index: idx, name: fmt.Sprintf("d%05d", idx), protocol: []string{"https", "wss", "mqtts"}[idx%3], grant: g}
			d.newSecureDevice()
			s.devices = append(s.devices, d)
		}
	}
	result := Map{}
	if s.connected < n {
		connected := waveFor(s.devices[s.connected:n], "connect")
		result["connect"] = connected
		if connected["success"] != connected["attempts"] {
			return result
		}
		s.connected = n
	}
	if n > prev {
		result["enroll"] = waveFor(s.devices[prev:n], "register")
	}
	return result
}

// When stepping down, the previous level's surplus seats can remain visible
// for 120 s. Count the exact active cohort by device code; retain the raw total.
func capacitySeats(n int) Map {
	var res struct {
		Total int `json:"total_online"`
		Nodes []struct {
			Device  string `json:"device_code"`
			License uint   `json:"license_id"`
			Product uint   `json:"product_id"`
			Node    uint   `json:"node_id"`
		} `json:"nodes"`
	}
	check(json.Unmarshal(admin("/monitor/online", nil), &res))
	members, licenses, nodes := make(map[int]bool), make(map[uint]bool), make(map[uint]bool)
	for _, v := range res.Nodes {
		if len(v.Device) != 6 || v.Device[0] != 'd' || v.Product != 1 || v.Node == 0 || v.License == 0 {
			log.Fatal("unexpected online identity")
		}
		i, err := strconv.Atoi(v.Device[1:])
		check(err)
		if i < n {
			members[i], licenses[v.License], nodes[v.Node] = true, true, true
		}
	}
	return Map{"all": res.Total, "devices": len(members), "licenses": len(licenses), "nodes": len(nodes)}
}
