package app

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var zteCellStart = regexp.MustCompile(`CellInfo(Nr|Lte):\{\s*mRegistered=(YES|NO)\b`)
var zteCellField = regexp.MustCompile(`(\w+)\s*=\s*(-?\d+)\b`)
var zteCellBand = regexp.MustCompile(`\bmBands\s*=\s*\[(\d+)`)

const ztePreferenceFields = "network_net_select,net_select"

const (
	zteGSMMask   = 1<<0 | 1<<1 | 1<<15
	zteWCDMAMask = 1<<2 | 1<<7 | 1<<8 | 1<<9 | 1<<14
)

var ztePreferenceMasks = map[string]uint64{
	"0": nrMask | lteMask | zteWCDMAMask | zteGSMMask,
	"1": lteMask | zteWCDMAMask,
	"2": zteWCDMAMask,
	"3": nrMask | lteMask,
	"4": nrMask,
	"5": lteMask,
}

func ztePreferenceMode(mask uint64) string {
	// Android can report LTE-CA alongside LTE, and only one member of the UMTS family.
	if mask&(1<<18) != 0 {
		mask = mask&^(1<<18) | lteMask
	}
	if mask&zteWCDMAMask != 0 {
		mask |= zteWCDMAMask
	}
	if mask == ztePreferenceMasks["0"] {
		return "0"
	}
	mask &^= zteGSMMask
	for mode, candidate := range ztePreferenceMasks {
		if mask == candidate&^zteGSMMask {
			return mode
		}
	}
	return ""
}

func (z *zteAPI) systemNetworkPreference(ctx context.Context) (nrPreference, error) {
	sub, err := activeDataSubscription(ctx, z.preferenceRun)
	if err != nil {
		return nrPreference{}, err
	}
	pref, _, err := readSubscriptionPreference(ctx, z.preferenceRun, sub)
	return pref, err
}

func (z *zteAPI) systemPreferredMode(ctx context.Context) (string, error) {
	pref, err := z.systemNetworkPreference(ctx)
	if err != nil {
		return "", err
	}
	if recovery := z.nrRecovery; recovery != nil && pref.Mask == nrMask {
		recovery.mu.Lock()
		if previous := recovery.log.Restore; previous != nil && previous.Sub == pref.Sub && previous.Slot == pref.Slot {
			pref.Mask = previous.Mask
		}
		recovery.mu.Unlock()
	}
	mode := ztePreferenceMode(pref.Mask)
	if mode == "" {
		return "", fmt.Errorf("当前系统选网模式不在列表中")
	}
	return mode, nil
}

func (z *zteAPI) setSystemNetworkPreference(ctx context.Context, requested string) (object, error) {
	mask := ztePreferenceMasks[requested]
	if recovery := z.nrRecovery; recovery != nil && recovery.restoreDue() {
		// Finish restoring the temporary probe before accepting an explicit selection.
		if err := recovery.restore(ctx, z.preferenceRun); err != nil {
			return nil, err
		}
	}
	current, err := z.systemNetworkPreference(ctx)
	if err != nil {
		return nil, err
	}
	if ztePreferenceMode(current.Mask) != requested {
		if err := setNRPreference(ctx, z.preferenceRun, current.Slot, mask); err != nil {
			return nil, err
		}
		z.cellAt = time.Time{}
		if !zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
			pref, err := z.systemNetworkPreference(ctx)
			return err == nil && pref.Sub == current.Sub && pref.Slot == current.Slot && ztePreferenceMode(pref.Mask) == requested
		}) {
			return nil, fmt.Errorf("系统未确认首选网络已保存")
		}
	}
	return object{"code": 200, "networkselection": requested}, nil
}

func parseZTENRNeighbors(reply string, serving object) []object {
	if !strings.HasSuffix(strings.TrimSpace(reply), "\nOK") {
		return nil
	}
	const fieldsPerCell = 8
	for line := range strings.SplitSeq(reply, "\n") {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "+SPQ5GNCELLEX:")
		if !ok {
			continue
		}
		// The serving measurement is followed by a neighbor count and one record per neighbor.
		fields := strings.Split(strings.TrimRight(strings.TrimSpace(data), ","), ",")
		if len(fields) <= fieldsPerCell {
			return nil
		}
		number, err := strconv.Atoi(strings.TrimSpace(fields[fieldsPerCell]))
		if err != nil || number < 0 || number > len(fields)/fieldsPerCell || len(fields) != fieldsPerCell+1+number*fieldsPerCell {
			return nil
		}
		primary := object{"rat": "NR"}
		mergeCellRadioFields(primary, fields[1], fields[0], "")
		for _, field := range []string{"channel", "pci"} {
			if primary[field] == nil || (serving[field] != nil && serving[field] != primary[field]) {
				return nil
			}
		}
		neighbors := make([]object, 0, min(number, 20))
		for i := fieldsPerCell + 1; i < len(fields) && len(neighbors) < 20; i += fieldsPerCell {
			cell := object{"rat": "NR"}
			mergeCellRadioFields(cell, fields[i+1], fields[i], "")
			if cell["channel"] == nil || cell["pci"] == nil || (primary["channel"] == cell["channel"] && primary["pci"] == cell["pci"]) {
				continue
			}
			if cell["channel"] == primary["channel"] && serving["band"] != nil {
				cell["band"] = serving["band"]
			}
			if rsrp, err := strconv.Atoi(strings.TrimSpace(fields[i+2])); err == nil && rsrp >= -20000 && rsrp < 0 {
				cell["rsrp"] = float64(rsrp) / 100
			}
			neighbors = append(neighbors, cell)
		}
		return neighbors
	}
	return nil
}

func (z *zteAPI) cellLockStatus(ctx context.Context) (object, error) {
	raw, err := z.read(ctx, "locked_cell_info,neighbor_cell_info")
	if err != nil {
		return nil, err
	}
	list, ok := raw["locked_cell_info"].([]any)
	if !ok {
		return nil, fmt.Errorf("中兴未返回锁定小区列表")
	}
	view := object{"code": 200, "lock": "0", "locked_cell_info": list, "rat": "7", "arfcn": "0", "cellid": "0"}
	neighbors := []object{}
	for _, item := range asList(raw["neighbor_cell_info"]) {
		row := asObject(item)
		channel, channelErr := strconv.Atoi(stockText(row, "earfcn", "arfcn"))
		pci, pciErr := strconv.Atoi(stockText(row, "pci"))
		if channelErr != nil || pciErr != nil || channel < 0 || pci < 0 || channel > 3279165 || pci > 1007 {
			continue
		}
		rat := map[string]string{"12": "7", "16": "11"}[stockText(row, "rat")]
		if rat == "" && (channel > 262143 || pci > 503) {
			rat = "11"
		}
		neighbors = append(neighbors, object{"earfcn": channel, "pci": pci, "rat": rat,
			"band": stockText(row, "band"), "rsrp": stockText(row, "rsrp")})
	}
	view["neighbors"] = neighbors
	if len(list) != 0 {
		row := asObject(list[0])
		view["lock"] = "1"
		if stockText(row, "rat") != "12" {
			view["rat"] = "11"
		}
		view["arfcn"] = stockText(row, "earfcn", "arfcn")
		view["cellid"] = stockText(row, "pci")
	}
	return view, nil
}

func (z *zteAPI) setCellLock(ctx context.Context, fields object) (object, error) {
	var action string
	args := url.Values{}
	rat, channel, pci := "", "", ""
	lock := stockText(fields, "lock")
	switch lock {
	case "0":
		action = "UNLOCK_ALL_CELL"
	case "1":
		rat = map[string]string{"7": "12", "11": "16"}[stockText(fields, "rat")]
		arfcn, errA := strconv.Atoi(stockText(fields, "arfcn"))
		idx, errB := strconv.Atoi(stockText(fields, "cellid"))
		maxChannel, maxPCI := 262143, 503
		if rat == "16" {
			maxChannel, maxPCI = 3279165, 1007
		}
		if rat == "" || errA != nil || errB != nil || arfcn < 0 || arfcn > maxChannel || idx < 0 || idx > maxPCI {
			return nil, fmt.Errorf("请选择 LTE 或 NR，并填写该制式的有效 ARFCN 和 PCI")
		}
		channel, pci = strconv.Itoa(arfcn), strconv.Itoa(idx)
		action = "CELL_LOCK"
		args = url.Values{"rat": {rat}, "earfcn": {channel}, "pci": {pci}}
	default:
		return nil, fmt.Errorf("无效的小区锁定开关")
	}
	if _, err := z.write(ctx, action, args); err != nil {
		return nil, err
	}
	var confirmed object
	if !zteWait(ctx, 4*time.Second, func(ctx context.Context) bool {
		status, err := z.cellLockStatus(ctx)
		if err != nil {
			return false
		}
		confirmed = status
		if lock == "0" {
			return stockText(status, "lock") == "0"
		}
		for _, item := range asList(status["locked_cell_info"]) {
			row := asObject(item)
			if stockText(row, "rat") == rat && stockText(row, "earfcn", "arfcn") == channel && stockText(row, "pci") == pci {
				return true
			}
		}
		return false
	}) {
		return nil, fmt.Errorf("中兴未确认新的锁定小区配置")
	}
	return confirmed, nil
}

func (z *zteAPI) setNetworkPreference(ctx context.Context, requested string) (object, error) {
	mode := map[string]string{"0": "WL_AND_5G", "1": "WCDMA_AND_LTE", "2": "Only_WCDMA", "3": "LTE_AND_5G", "4": "Only_5G", "5": "Only_LTE"}[requested]
	if mode == "" {
		return nil, fmt.Errorf("无效的蜂窝网络模式")
	}
	if z.preferenceRun != nil {
		return z.setSystemNetworkPreference(ctx, requested)
	}
	reply, err := z.write(ctx, "SET_BEARER_PREFERENCE", url.Values{"BearerPreference": {mode}})
	if err != nil {
		return nil, err
	}
	z.cellAt = time.Time{}
	if !zteWait(ctx, 6*time.Second, func(ctx context.Context) bool {
		status, err := z.read(ctx, ztePreferenceFields)
		value := stockText(status, "network_net_select", "net_select")
		return err == nil && value != "" && zteModeFromPreference(value) == requested
	}) {
		return nil, fmt.Errorf("中兴未确认所选蜂窝模式已生效")
	}
	return reply, nil
}

func (z *zteAPI) setNRMode(ctx context.Context, cmd int, fields object) (object, error) {
	key := "nsa_switch"
	if cmd == 166 {
		key = "sa_switch"
	}
	requested := stockText(fields, key)
	if requested != "0" && requested != "1" {
		return nil, fmt.Errorf("无效的 5G 模式开关")
	}
	status, err := z.read(ctx, ztePreferenceFields)
	if err != nil {
		return nil, err
	}
	mode := stockText(status, "network_net_select", "net_select")
	if mode == "" {
		return nil, fmt.Errorf("无法读取当前蜂窝模式")
	}
	current := zteModeFromPreference(mode)
	nsa, sa := current == "0" || current == "3", current == "0" || current == "4"
	if cmd == 165 {
		nsa = requested == "1"
	} else {
		sa = requested == "1"
	}
	next := current
	switch {
	case nsa && sa:
		next = "0"
	case nsa:
		next = "3"
	case sa:
		next = "4"
	case current == "0" || current == "3" || current == "4":
		next = "5"
	}
	if next == current {
		return object{"code": 200, "networkselection": current}, nil
	}
	return z.setNetworkPreference(ctx, next)
}

func mergeZTENetworkInformation(raw, info object) {
	for key, alias := range map[string]string{
		"nr5g_pci": "Nr_pci", "nr5g_cell_id": "Nr_cell_id", "nr5g_earfcn": "Nr_fcn", "nr5g_action_band": "Nr_bands", "tac": "nr_tac",
		"lte_pci": "Lte_pci", "lte_cell_id": "Lte_cell_id", "lte_earfcn": "Lte_fcn", "lte_band": "Lte_bands",
		"Z5g_rsrp": "Nr_signal_strength", "Z5g_rsrq": "nr_rsrq", "Z5g_SINR": "Nr_snr", "lte_rsrp": "Lte_signal_strength", "lte_snr": "Lte_snr",
	} {
		value := stockText(info, alias)
		if value != "" && value != "2147483647" && value != "9223372036854775807" && value != "--" {
			raw[key] = value
		}
	}
	for key, alias := range map[string]string{"nr5g_bandwidth": "Nr_band_widths", "lte_ca_pcell_bandwidth": "Lte_band_widths"} {
		if khz, err := strconv.Atoi(stockText(info, alias)); err == nil && khz >= 1000 && khz <= 400000 {
			raw[key] = strconv.FormatFloat(float64(khz)/1000, 'f', -1, 64) + " MHz"
		}
	}
	// Goform's network_information uses Android's NR radio technology code.
	if stockText(info, "network_type") == "20" && stockText(raw, "network_type") == "5G" {
		raw["mode_info"] = "NR SA"
	}
	for _, key := range []string{"plmn", "nr_rssi", "lte_rssi", "neighbor_cell_info"} {
		if value, exists := info[key]; exists {
			raw[key] = value
		}
	}
}

// Additional radio fields used by the MC801A and MC888 Goform family.
const zteCrossFirmwareRadioFields = ",lte_ca_pcell_arfcn,nr5g_action_channel,Z5g_dlEarfcn,ZCELLINFO_band,Z5g_CELL_ID"

func zteFactoryServingCell(raw object) object {
	mode := strings.ToUpper(stockText(raw, "network_type"))
	var rat, pci, channel, band, id, area string
	switch {
	case strings.Contains(mode, "NSA") || strings.Contains(mode, "ENDC") || stockText(raw, "mode_info") == "NR NSA",
		strings.Contains(mode, "LTE") || strings.Contains(mode, "4G"):
		rat, pci, channel = "LTE", stockText(raw, "lte_pci"), stockText(raw, "lte_earfcn")
		band, id, area = stockText(raw, "lte_ca_pcell_band", "lte_band"), stockText(raw, "lte_cell_id"), stockText(raw, "lte_tac")
	case strings.Contains(mode, "NR") || strings.Contains(mode, "5G"):
		rat, pci, channel = "NR", stockText(raw, "nr5g_pci"), stockText(raw, "nr5g_earfcn")
		band, id, area = stockText(raw, "nr5g_action_band"), stockText(raw, "nr5g_cell_id", "Z5g_CELL_ID"), stockText(raw, "tac")
	default:
		return nil
	}
	cell := object{"rat": rat}
	mergeCellRadioFields(cell, pci, channel, band)
	if rat == "LTE" {
		mergeCellRadioFields(cell, "", stockText(raw, "lte_ca_pcell_arfcn"), "")
	} else {
		mergeCellRadioFields(cell, "", stockText(raw, "nr5g_action_channel"), stockText(raw, "ZCELLINFO_band"))
		mergeCellRadioFields(cell, "", stockText(raw, "Z5g_dlEarfcn"), "")
	}
	for key, value := range map[string]string{"id": id, "area": area} {
		if value != "" && value != "-1" && value != "--" && value != "2147483647" && value != "9223372036854775807" {
			cell[key] = value
		}
	}
	if plmn := stockText(raw, "plmn"); operatorNumeric.MatchString(plmn) {
		cell["mcc"], cell["mnc"] = plmn[:3], plmn[3:]
	}
	return cell
}

func zteServingCell(registry, raw object) object {
	serving := asObject(registry["serving"])
	factory := asObject(raw["serving"])
	if len(serving) == 0 {
		return factory
	}
	if len(factory) == 0 {
		return serving
	}
	for _, field := range []string{"rat", "id", "channel", "pci"} {
		if factory[field] != nil && serving[field] != nil && factory[field] != serving[field] {
			return serving
		}
	}
	merged := maps.Clone(serving)
	for field, value := range factory {
		if merged[field] == nil {
			merged[field] = value
		}
	}
	return merged
}

func mergeCellRadioFields(cell object, pci, channel, band string) {
	maxPCI, maxChannel, prefix := 503, 262143, "B"
	switch cell["rat"] {
	case "NR":
		maxPCI, maxChannel, prefix = 1007, 3279165, "n"
	case "LTE":
	default:
		return
	}
	for _, field := range []struct {
		key, value, prefix string
		min, max           int
	}{
		{"pci", pci, "", 0, maxPCI},
		{"channel", channel, "", 0, maxChannel},
		{"band", strings.TrimLeft(strings.TrimSpace(band), "nNBb"), prefix, 1, 1024},
	} {
		if value, err := strconv.Atoi(strings.TrimSpace(field.value)); cell[field.key] == nil && err == nil && value >= field.min && value <= field.max {
			cell[field.key] = field.prefix + strconv.Itoa(value)
		}
	}
}

func zteRegistryCell(output string, slot int32) object {
	result := object{}
	active := false
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if id, ok := strings.CutPrefix(line, "Phone Id="); ok {
			active = id == strconv.Itoa(int(slot))
			continue
		}
		if !active {
			continue
		}
		switch {
		case strings.HasPrefix(line, "mTelephonyDisplayInfo="):
			switch {
			case strings.Contains(line, "network=NR,"):
				result["mode_info"] = "NR SA"
			case strings.Contains(line, "override=NR_NSA"):
				result["mode_info"] = "NR NSA"
			}
		case strings.HasPrefix(line, "mCellInfo="):
			mergeZTERegisteredCells(result, line)
		}
	}
	return result
}

func mergeZTERegisteredCells(result object, line string) {
	starts := zteCellStart.FindAllStringSubmatchIndex(line, -1)
	for i, start := range starts {
		if line[start[4]:start[5]] != "YES" {
			continue
		}
		end := len(line)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		cell := line[start[1]:end]
		fields := map[string]string{"mPci": "nr5g_pci", "mTac": "tac", "mNrArfcn": "nr5g_earfcn", "mNci": "nr5g_cell_id",
			"ssRsrp": "Z5g_rsrp", "ssRsrq": "Z5g_rsrq", "ssSinr": "Z5g_SINR"}
		bandKey := "nr5g_action_band"
		if line[start[2]:start[3]] == "Lte" {
			fields = map[string]string{"mPci": "lte_pci", "mTac": "lte_tac", "mEarfcn": "lte_earfcn", "mCi": "lte_cell_id",
				"rsrp": "lte_rsrp", "rsrq": "lte_rsrq", "rssnr": "lte_snr", "cqi": "cqi", "mBandwidth": "lte_ca_pcell_bandwidth"}
			bandKey = "lte_band"
		}
		for _, field := range zteCellField.FindAllStringSubmatch(cell, -1) {
			key := fields[field[1]]
			value, err := strconv.ParseInt(field[2], 10, 64)
			if key == "" || result[key] != nil || err != nil || value == 2147483647 || value == 9223372036854775807 {
				continue
			}
			if key == "lte_ca_pcell_bandwidth" {
				value /= 1000 // Android exposes LTE bandwidth in kHz.
			}
			result[key] = strconv.FormatInt(value, 10)
		}
		if band := zteCellBand.FindStringSubmatch(cell); len(band) != 0 && result[bandKey] == nil {
			result[bandKey] = band[1]
		}
	}
}

// Called while holding z.mu. The original Goform status remains the primary source.
func (z *zteAPI) mergeCurrentCell(ctx context.Context, raw object) {
	mode := strings.ToUpper(stockText(raw, "network_type"))
	if !(strings.Contains(mode, "5G") || strings.Contains(mode, "NR") || strings.Contains(mode, "LTE") || strings.Contains(mode, "4G")) {
		return
	}
	slot := z.slot.Load()
	if time.Since(z.cellAt) >= 8*time.Second || z.cellSlot != slot {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		output, err := exec.CommandContext(probe, "/system/bin/dumpsys", "telephony.registry").Output()
		z.cell = nil
		if err == nil {
			z.cell = zteRegistryCell(string(output), slot)
		}
		z.cellAt, z.cellSlot = time.Now(), slot
	}
	for key, value := range z.cell {
		if stockText(raw, key) == "" {
			raw[key] = value
		}
	}
}
