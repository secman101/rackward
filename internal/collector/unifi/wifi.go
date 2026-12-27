package unifi

import (
	"slices"
	"strings"

	"github.com/Bestbow35/rackward/internal/collector"
	"github.com/Bestbow35/rackward/internal/model"
)

// parseWiFi reports every AP's radios and the wireless clients on it (M23,
// decision 0038), from stat/device's radio tables and stat/sta. Read-only
// data the collector already fetches.
func parseWiFi(snap *collector.Snapshot, devs []wireDevice, clients []wireClient) {
	keys := map[string]bool{}
	for _, d := range snap.Devices {
		keys[d.Key] = true
	}
	aps := map[string]*model.WiFiAP{}
	var order []string
	for _, d := range devs {
		mac := model.MustMAC(d.MAC)
		if mac == "" || deviceKind(d.Type) != model.KindAP && len(d.RadioTable) == 0 {
			continue
		}
		ap := &model.WiFiAP{DeviceKey: "mac:" + mac, Source: snap.Collector, Radios: radios(d), Clients: []model.WiFiClient{}}
		aps[mac] = ap
		order = append(order, mac)
	}
	for _, cl := range clients {
		if cl.IsWired {
			continue
		}
		mac, apMAC := model.MustMAC(cl.MAC), model.MustMAC(cl.ApMAC)
		ap := aps[apMAC]
		sig, ok := rawNum(cl.Signal)
		if mac == "" || ap == nil || !ok || sig >= 0 {
			continue
		}
		c := model.WiFiClient{MAC: mac, Band: model.BandOf(cl.Radio), Channel: cl.Channel, SignalDBm: int(sig),
			TxMbps: float64(cl.TxRate) / 1000, RxMbps: float64(cl.RxRate) / 1000}
		if c.Band == "" {
			c.Band = model.BandOfChannel(cl.Channel)
		}
		switch {
		case keys["mac:"+mac]:
			c.DeviceKey = "mac:" + mac
		case keys["client:"+mac]:
			c.DeviceKey = "client:" + mac
		}
		if n, ok := rawNum(cl.Noise); ok && n < 0 {
			v := int(n)
			c.NoiseDBm = &v
		}
		if s, ok := rawNum(cl.Satisfaction); ok && s >= 0 && s <= 100 {
			v := int(s)
			c.Satisfaction = &v
		}
		ap.Clients = append(ap.Clients, c)
	}
	meshUplinks(snap, devs, aps)
	for _, mac := range order {
		ap := aps[mac]
		slices.SortFunc(ap.Clients, func(a, b model.WiFiClient) int { return strings.Compare(a.MAC, b.MAC) })
		snap.WiFi = append(snap.WiFi, *ap)
	}
}

// wirelessUplink: the device reaches the network over Wi-Fi (a mesh AP or a
// device bridge).
func wirelessUplink(d wireDevice) bool { return d.Uplink != nil && d.Uplink.Type == "wireless" }

// wirelessIface: an LLDP local port that is a radio's virtual interface, on
// either end of a wireless backhaul: vwireap16 (the parent), vwiresta1 (the
// child), mld0 (Wi-Fi 7 multi-link), or whatever the uplink is named.
func wirelessIface(d wireDevice, name string) bool {
	return strings.HasPrefix(name, "vwire") || strings.HasPrefix(name, "mld") ||
		wirelessUplink(d) && name != "" && name == d.Uplink.Name
}

// meshUplinks puts each wirelessly uplinked device on its parent AP, as a
// Wi-Fi client of it: stat/sta doesn't list UniFi's own devices.
func meshUplinks(snap *collector.Snapshot, devs []wireDevice, aps map[string]*model.WiFiAP) {
	for _, d := range devs {
		mac := model.MustMAC(d.MAC)
		if mac == "" || !wirelessUplink(d) {
			continue
		}
		parent := aps[model.MustMAC(d.Uplink.UplinkMAC)]
		// uplink_mac missing or not the AP's own: ask LLDP over the uplink.
		for _, l := range d.LLDPTable {
			if parent == nil && wirelessIface(d, l.LocalPortName) {
				parent = aps[model.MustMAC(l.ChassisID)]
			}
		}
		if parent == nil {
			snap.Warnf("stat/device %s: wireless uplink to %q, which is not a known access point", d.Name, d.Uplink.UplinkMAC)
			continue
		}
		if parent.DeviceKey == "mac:"+mac || slices.ContainsFunc(parent.Clients, func(c model.WiFiClient) bool { return c.MAC == mac }) {
			continue
		}
		u := d.Uplink
		// The uplink's rates are the child's own; a client's are the AP's: swapped.
		c := model.WiFiClient{DeviceKey: "mac:" + mac, MAC: mac, Band: model.BandOf(u.Radio), Channel: u.Channel,
			TxMbps: float64(u.RxRate) / 1000, RxMbps: float64(u.TxRate) / 1000}
		if c.Band == "" {
			c.Band = model.BandOfChannel(u.Channel)
		}
		if s, ok := rawNum(u.Signal); ok && s < 0 {
			c.SignalDBm = int(s)
		}
		parent.Clients = append(parent.Clients, c)
	}
}

// radios merges a device's radio settings with what each radio runs now:
// the running channel and power win over settings ("auto").
func radios(d wireDevice) []model.WiFiRadio {
	out := []model.WiFiRadio{}
	idx := map[string]int{}
	for _, r := range d.RadioTable {
		band := model.BandOf(r.Radio)
		if band == "" {
			continue
		}
		x := model.WiFiRadio{Band: band, Name: r.Radio}
		if ch, ok := rawNum(r.Channel); ok && ch > 0 {
			x.Channel = int(ch)
		}
		if w, ok := rawNum(r.HT); ok && w > 0 {
			x.WidthMHz = int(w)
		}
		if p, ok := rawNum(r.TxPower); ok && p > 0 {
			x.TxPowerDBm = model.F(p)
		} else if p, ok := rawNum(r.MaxTxPower); ok && p > 0 {
			x.TxPowerDBm = model.F(p)
		}
		if g, ok := rawNum(r.AntennaGain); ok {
			x.AntennaGainDBi = model.F(g)
		}
		idx[r.Radio] = len(out)
		out = append(out, x)
	}
	for _, s := range d.RadioTableStats {
		i, ok := idx[s.Radio]
		if !ok {
			band := model.BandOf(s.Radio)
			if band == "" {
				continue
			}
			i = len(out)
			idx[s.Radio] = i
			out = append(out, model.WiFiRadio{Band: band, Name: s.Radio})
		}
		x := &out[i]
		if ch, ok := rawNum(s.Channel); ok && ch > 0 {
			x.Channel = int(ch)
		}
		if p, ok := rawNum(s.TxPower); ok && p > 0 {
			x.TxPowerDBm = model.F(p)
		}
		x.Clients = s.NumSta
		if u, ok := rawNum(s.CuTotal); ok && u >= 0 && u <= 100 {
			x.UtilPct = model.F(u)
		}
	}
	return out
}
