package idracsim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// Faults configures optional chaos/lying-BMC behaviors for testing marto's
// read-back verification and Dell iDRAC recovery loops.
type Faults struct {
	DisableSessions      bool // Return 404 for SessionService/Sessions (forces Basic Auth fallback)
	IgnoreFirstInsert    int  // Silently return 204 on N InsertMedia calls without mounting
	IgnoreFirstBootPatch int  // Silently return 204 on N System.Boot PATCH calls
	IgnoreGracefulOff    bool // Ignore ACPI GracefulShutdown (forces ForceOff escalation)
}

// Simulator is a lightweight contract and fault-injection stub covering the
// subset of Dell PowerEdge (iDRAC9) Redfish endpoints exercised by marto.
// It is NOT a full iDRAC firmware emulator; for real VM boot tests pair marto
// with OpenStack sushy-tools + QEMU or recorded DMTF/Dell Redfish fixtures.
type Simulator struct {
	mu           sync.Mutex
	model        string
	powerState   string
	healthRollup string
	bootTarget   string
	bootEnabled  string
	bootMode     string
	secureBoot   bool
	cdImage      string
	cdInserted   bool
	usbImage     string
	usbInserted  bool
	bios         map[string]any
	pendingBIOS  map[string]any
	firmware     map[string]string
	jobs         map[string]*lcJob
	jobSeq       int
	volumes      []string
	sessions     map[string]bool
	sessionSeq   int
	faults       Faults
	stats        Stats
}

type lcJob struct {
	ID         string
	Target     string
	State      string
	Percent    int
	Message    string
	OnComplete func()
}

// Stats tracks simulator activity for test assertions and observability.
type Stats struct {
	SessionCreates int
	SessionDeletes int
	BMCResets      int
	JobsCreated    int
	JobsCompleted  int
	VMediaMounts   int
}

func New(faults Faults) *Simulator {
	return &Simulator{
		model:        "PowerEdge R650",
		powerState:   "Off",
		healthRollup: "OK",
		bootTarget:   "Hdd",
		bootEnabled:  "Once",
		bootMode:     "UEFI",
		bios: map[string]any{
			"BootMode":           "Uefi",
			"ProcVirtualization": "Enabled",
			"SriovGlobalEnable":  "Disabled",
			"SysProfile":         "PerfPerWattOptimizedDapc",
		},
		firmware: map[string]string{
			"BIOS":  "2.18.0",
			"iDRAC": "7.10.50.00",
			"PERC":  "52.26.0-5179",
		},
		jobs:     make(map[string]*lcJob),
		sessions: make(map[string]bool),
		faults:   faults,
	}
}

func (s *Simulator) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

func (s *Simulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	writeJSON := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}

	p := strings.TrimRight(r.URL.Path, "/")
	if p == "" {
		p = "/"
	}

	switch {
	case r.Method == http.MethodGet && p == "/redfish/v1":
		writeJSON(200, map[string]any{
			"@odata.id":      "/redfish/v1",
			"RedfishVersion": "1.18.0",
			"Vendor":         "Dell",
			"Systems":        map[string]string{"@odata.id": "/redfish/v1/Systems"},
			"Managers":       map[string]string{"@odata.id": "/redfish/v1/Managers"},
			"UpdateService":  map[string]string{"@odata.id": "/redfish/v1/UpdateService"},
			"Registries":     map[string]string{"@odata.id": "/redfish/v1/Registries"},
			"SessionService": map[string]string{"@odata.id": "/redfish/v1/SessionService"},
		})

	case r.Method == http.MethodPost && p == "/redfish/v1/SessionService/Sessions":
		if s.faults.DisableSessions {
			w.WriteHeader(404)
			return
		}
		s.sessionSeq++
		s.stats.SessionCreates++
		tok := fmt.Sprintf("idrac-sim-session-%d", s.sessionSeq)
		s.sessions[tok] = true
		w.Header().Set("X-Auth-Token", tok)
		w.Header().Set("Location", fmt.Sprintf("/redfish/v1/SessionService/Sessions/%d", s.sessionSeq))
		writeJSON(201, map[string]any{"Id": fmt.Sprintf("%d", s.sessionSeq)})

	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/redfish/v1/SessionService/Sessions/"):
		s.stats.SessionDeletes++
		if tok := r.Header.Get("X-Auth-Token"); tok != "" {
			delete(s.sessions, tok)
		}
		w.WriteHeader(204)

	case r.Method == http.MethodPost && p == "/redfish/v1/Managers/iDRAC.Embedded.1/Oem/Dell/DellLCService/Actions/DellLCService.GetRemoteServicesAPIStatus":
		writeJSON(200, map[string]string{"LCStatus": "Ready", "Status": "Ready"})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{{"@odata.id": "/redfish/v1/Systems/System.Embedded.1"}},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1":
		w.Header().Set("ETag", `"idrac-etag-1"`)
		writeJSON(200, map[string]any{
			"@odata.id":    "/redfish/v1/Systems/System.Embedded.1",
			"Id":           "System.Embedded.1",
			"Manufacturer": "Dell Inc.",
			"Model":        s.model,
			"SerialNumber": "SVCTAG1",
			"HostName":     "r650-node-1",
			"BiosVersion":  s.firmware["BIOS"],
			"PowerState":   s.powerState,
			"Status":       map[string]string{"State": "Enabled", "Health": "OK", "HealthRollup": s.healthRollup},
			"ProcessorSummary": map[string]any{
				"Count":                 2,
				"LogicalProcessorCount": 64,
				"Model":                 "Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz",
			},
			"MemorySummary": map[string]any{
				"TotalSystemMemoryGiB": 256,
			},
			"Boot": map[string]string{
				"BootSourceOverrideTarget":  s.bootTarget,
				"BootSourceOverrideEnabled": s.bootEnabled,
				"BootSourceOverrideMode":    s.bootMode,
			},
			"Bios":               map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Bios"},
			"SecureBoot":         map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/SecureBoot"},
			"Processors":         map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Processors"},
			"Memory":             map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Memory"},
			"EthernetInterfaces": map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/EthernetInterfaces"},
			"Storage":            map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Storage"},
			"Links": map[string]any{
				"ManagedBy": []map[string]string{{"@odata.id": "/redfish/v1/Managers/iDRAC.Embedded.1"}},
			},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Processors":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Processors/CPU.Socket.1"},
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Processors/CPU.Socket.2"},
			},
		})

	case r.Method == http.MethodGet && strings.HasPrefix(p, "/redfish/v1/Systems/System.Embedded.1/Processors/CPU.Socket."):
		id := strings.TrimPrefix(p, "/redfish/v1/Systems/System.Embedded.1/Processors/")
		writeJSON(200, map[string]any{
			"Id":                    id,
			"Manufacturer":          "Intel",
			"Model":                 "Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz",
			"ProcessorArchitecture": "x86",
			"InstructionSet":        "x86-64",
			"TotalCores":            16,
			"TotalThreads":          32,
			"MaxSpeedMHz":           3200,
			"Status":                map[string]string{"State": "Enabled", "Health": "OK"},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Memory":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Memory/DIMM.Socket.A1"},
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Memory/DIMM.Socket.B1"},
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Memory/DIMM.Socket.A2"},
			},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Memory/DIMM.Socket.A2":
		writeJSON(200, map[string]any{
			"Id":          "DIMM.Socket.A2",
			"CapacityMiB": 0,
			"Status":      map[string]string{"State": "Absent"},
		})

	case r.Method == http.MethodGet && strings.HasPrefix(p, "/redfish/v1/Systems/System.Embedded.1/Memory/DIMM.Socket."):
		id := strings.TrimPrefix(p, "/redfish/v1/Systems/System.Embedded.1/Memory/")
		writeJSON(200, map[string]any{
			"Id":          id,
			"CapacityMiB": 131072,
			"Status":      map[string]string{"State": "Enabled", "Health": "OK"},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/EthernetInterfaces":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/EthernetInterfaces/NIC.Integrated.1-1-1"},
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/EthernetInterfaces/NIC.Integrated.1-2-1"},
			},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/EthernetInterfaces/NIC.Integrated.1-1-1":
		writeJSON(200, map[string]any{
			"Id":               "NIC.Integrated.1-1-1",
			"Name":             "Integrated NIC 1 Port 1",
			"MACAddress":       "B0:7B:25:11:22:33",
			"SpeedMbps":        25000,
			"LinkStatus":       "LinkUp",
			"InterfaceEnabled": true,
			"Status":           map[string]string{"State": "Enabled", "Health": "OK"},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/EthernetInterfaces/NIC.Integrated.1-2-1":
		writeJSON(200, map[string]any{
			"Id":               "NIC.Integrated.1-2-1",
			"Name":             "Integrated NIC 1 Port 2",
			"MACAddress":       "B0:7B:25:11:22:34",
			"SpeedMbps":        25000,
			"LinkStatus":       "LinkDown",
			"InterfaceEnabled": true,
			"Status":           map[string]string{"State": "Enabled", "Health": "OK"},
		})

	case r.Method == http.MethodPatch && p == "/redfish/v1/Systems/System.Embedded.1":
		if s.faults.IgnoreFirstBootPatch > 0 {
			s.faults.IgnoreFirstBootPatch--
			w.WriteHeader(204)
			return
		}
		var body struct {
			Boot map[string]string `json:"Boot"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v := body.Boot["BootSourceOverrideTarget"]; v != "" {
			s.bootTarget = v
		}
		if v := body.Boot["BootSourceOverrideEnabled"]; v != "" {
			s.bootEnabled = v
		}
		if v := body.Boot["BootSourceOverrideMode"]; v != "" {
			s.bootMode = v
		}
		w.WriteHeader(204)

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/SecureBoot":
		writeJSON(200, map[string]any{"SecureBootEnable": s.secureBoot})

	case r.Method == http.MethodPatch && p == "/redfish/v1/Systems/System.Embedded.1/SecureBoot":
		var body struct {
			SecureBootEnable bool `json:"SecureBootEnable"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.secureBoot = body.SecureBootEnable
		w.WriteHeader(204)

	case r.Method == http.MethodPost && p == "/redfish/v1/Systems/System.Embedded.1/Actions/ComputerSystem.Reset":
		var body struct {
			ResetType string `json:"ResetType"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.ResetType {
		case "On", "ForceRestart", "GracefulRestart":
			s.powerState = "On"
			s.advanceScheduledJobsLocked()
		case "GracefulShutdown":
			if !s.faults.IgnoreGracefulOff {
				s.powerState = "Off"
			}
		case "ForceOff":
			s.powerState = "Off"
		}
		w.WriteHeader(204)

	case r.Method == http.MethodGet && p == "/redfish/v1/Managers":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{{"@odata.id": "/redfish/v1/Managers/iDRAC.Embedded.1"}},
		})

	case r.Method == http.MethodPost && p == "/redfish/v1/Managers/iDRAC.Embedded.1/Actions/Manager.Reset":
		s.stats.BMCResets++
		s.faults.IgnoreFirstInsert = 0
		clear(s.sessions)
		w.WriteHeader(204)

	case r.Method == http.MethodGet && p == "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{
				{"@odata.id": "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/CD"},
				{"@odata.id": "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/RemovableDisk"},
			},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/CD":
		writeJSON(200, map[string]any{
			"@odata.id":      p,
			"Id":             "CD",
			"MediaTypes":     []string{"CD", "DVD"},
			"Image":          s.cdImage,
			"Inserted":       s.cdInserted,
			"WriteProtected": true,
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/RemovableDisk":
		writeJSON(200, map[string]any{
			"@odata.id":      p,
			"Id":             "RemovableDisk",
			"MediaTypes":     []string{"USBStick"},
			"Image":          s.usbImage,
			"Inserted":       s.usbInserted,
			"WriteProtected": true,
		})

	case r.Method == http.MethodPost && strings.HasSuffix(p, "/VirtualMedia.InsertMedia"):
		if s.faults.IgnoreFirstInsert > 0 {
			s.faults.IgnoreFirstInsert--
			w.WriteHeader(204)
			return
		}
		var body struct {
			Image string `json:"Image"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(p, "/CD/") {
			if s.cdInserted {
				w.WriteHeader(409)
				return
			}
			s.cdImage = body.Image
			s.cdInserted = true
		} else {
			s.usbImage = body.Image
			s.usbInserted = true
		}
		s.stats.VMediaMounts++
		w.WriteHeader(204)

	case r.Method == http.MethodPost && strings.HasSuffix(p, "/VirtualMedia.EjectMedia"):
		if strings.Contains(p, "/CD/") {
			s.cdImage = ""
			s.cdInserted = false
		} else {
			s.usbImage = ""
			s.usbInserted = false
		}
		w.WriteHeader(204)

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Bios":
		writeJSON(200, map[string]any{
			"@odata.id":         p,
			"AttributeRegistry": "BiosAttributeRegistry.v1_0_0",
			"Attributes":        s.bios,
			"@Redfish.Settings": map[string]any{
				"SettingsObject": map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Bios/Settings"},
			},
		})

	case r.Method == http.MethodPatch && p == "/redfish/v1/Systems/System.Embedded.1/Bios/Settings":
		var body struct {
			Attributes map[string]any `json:"Attributes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.pendingBIOS = body.Attributes
		w.WriteHeader(200)

	case r.Method == http.MethodPost && p == "/redfish/v1/Systems/System.Embedded.1/Bios/Actions/Bios.ResetBios":
		s.bios["ProcVirtualization"] = "Enabled"
		s.bios["SriovGlobalEnable"] = "Disabled"
		w.WriteHeader(204)

	case r.Method == http.MethodGet && p == "/redfish/v1/Registries/BiosAttributeRegistry.v1_0_0":
		writeJSON(200, map[string]any{
			"Location": []map[string]string{
				{"Language": "en", "Uri": "/redfish/v1/Registries/BiosAttributeRegistry.v1_0_0.json"},
			},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Registries/BiosAttributeRegistry.v1_0_0.json":
		writeJSON(200, map[string]any{
			"RegistryEntries": map[string]any{
				"Attributes": []map[string]any{
					{"AttributeName": "BootMode", "Type": "Enumeration", "ReadOnly": false, "ResetRequired": true, "Value": []map[string]string{{"ValueName": "Bios"}, {"ValueName": "Uefi"}}},
					{"AttributeName": "ProcVirtualization", "Type": "Enumeration", "ReadOnly": false, "ResetRequired": true, "Value": []map[string]string{{"ValueName": "Enabled"}, {"ValueName": "Disabled"}}},
					{"AttributeName": "SriovGlobalEnable", "Type": "Enumeration", "ReadOnly": false, "ResetRequired": true, "Value": []map[string]string{{"ValueName": "Enabled"}, {"ValueName": "Disabled"}}},
				},
			},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs":
		members := make([]map[string]string, 0, len(s.jobs))
		for uri := range s.jobs {
			members = append(members, map[string]string{"@odata.id": uri})
		}
		writeJSON(200, map[string]any{"Members": members})

	case r.Method == http.MethodPost && p == "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs":
		pending := s.pendingBIOS
		s.pendingBIOS = nil
		uri := s.createJobLocked("BIOS.Setup.1-1", func() {
			for k, v := range pending {
				s.bios[k] = v
			}
		})
		w.Header().Set("Location", uri)
		w.WriteHeader(202)

	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/"):
		delete(s.jobs, p)
		w.WriteHeader(204)

	case r.Method == http.MethodGet && strings.HasPrefix(p, "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/"):
		job, ok := s.jobs[p]
		if !ok {
			w.WriteHeader(404)
			return
		}
		writeJSON(200, map[string]any{
			"Id":              job.ID,
			"JobState":        job.State,
			"PercentComplete": job.Percent,
			"Message":         job.Message,
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/UpdateService/FirmwareInventory":
		members := make([]map[string]string, 0, len(s.firmware))
		for k := range s.firmware {
			members = append(members, map[string]string{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/" + k})
		}
		writeJSON(200, map[string]any{"Members": members})

	case r.Method == http.MethodGet && strings.HasPrefix(p, "/redfish/v1/UpdateService/FirmwareInventory/"):
		comp := strings.TrimPrefix(p, "/redfish/v1/UpdateService/FirmwareInventory/")
		ver, ok := s.firmware[comp]
		if !ok {
			w.WriteHeader(404)
			return
		}
		writeJSON(200, map[string]string{"Id": comp, "Name": comp, "Version": ver})

	case r.Method == http.MethodPost && p == "/redfish/v1/UpdateService/Actions/UpdateService.SimpleUpdate":
		var body struct {
			ImageURI string   `json:"ImageURI"`
			Targets  []string `json:"Targets"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		uri := s.createJobLocked("UpdateService", func() {
			s.firmware["BIOS"] = "2.19.0"
		})
		w.Header().Set("Location", uri)
		w.WriteHeader(202)

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Storage":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1"}},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1":
		writeJSON(200, map[string]any{
			"@odata.id": p,
			"Id":        "RAID.Integrated.1-1",
			"Name":      "PERC H755 Front",
			"Drives": []map[string]string{
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Drives/Disk.Bay.0"},
				{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Drives/Disk.Bay.1"},
			},
			"Volumes": map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Volumes"},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Drives/Disk.Bay.0":
		writeJSON(200, map[string]any{
			"Id":            "Disk.Bay.0",
			"Name":          "Solid State Disk 0:1:0",
			"CapacityBytes": int64(960197124096),
			"Manufacturer":  "SAMSUNG",
			"Model":         "MZ7L3960HCJR-00A07",
			"SerialNumber":  "S64GNE0R100001",
			"MediaType":     "SSD",
			"Protocol":      "SATA",
			"Status":        map[string]string{"State": "Enabled", "Health": "OK"},
			"Identifiers": []map[string]string{
				{"DurableNameFormat": "NAA", "DurableName": "5002538F01A2B3C4"},
			},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Drives/Disk.Bay.1":
		writeJSON(200, map[string]any{
			"Id":               "Disk.Bay.1",
			"Name":             "Hard Disk 0:1:1",
			"CapacityBytes":    int64(2000398934016),
			"Manufacturer":     "SEAGATE",
			"Model":            "ST2000NM000B",
			"SerialNumber":     "Z4Z00002",
			"MediaType":        "HDD",
			"Protocol":         "SAS",
			"RotationSpeedRPM": 7200,
			"Status":           map[string]string{"State": "Enabled", "Health": "OK"},
		})

	case r.Method == http.MethodGet && p == "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Volumes":
		members := make([]map[string]string, 0, len(s.volumes))
		for _, v := range s.volumes {
			members = append(members, map[string]string{"@odata.id": v})
		}
		writeJSON(200, map[string]any{"Members": members})

	case r.Method == http.MethodPost && p == "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Volumes":
		volURI := fmt.Sprintf("/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Volumes/Disk.Virtual.%d", len(s.volumes))
		uri := s.createJobLocked("RAID.Integrated.1-1", func() {
			s.volumes = append(s.volumes, volURI)
		})
		w.Header().Set("Location", uri)
		w.WriteHeader(202)

	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Volumes/"):
		s.volumes = nil
		w.WriteHeader(204)

	default:
		w.WriteHeader(404)
	}
}

func (s *Simulator) createJobLocked(target string, onComplete func()) string {
	s.jobSeq++
	s.stats.JobsCreated++
	id := fmt.Sprintf("JID_%04d", s.jobSeq)
	uri := "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/" + id
	s.jobs[uri] = &lcJob{
		ID:         id,
		Target:     target,
		State:      "Scheduled",
		Percent:    0,
		Message:    "Job scheduled for next reboot",
		OnComplete: onComplete,
	}
	return uri
}

func (s *Simulator) advanceScheduledJobsLocked() {
	for _, job := range s.jobs {
		if job.State == "Scheduled" || job.State == "Running" {
			if job.OnComplete != nil {
				job.OnComplete()
				job.OnComplete = nil
			}
			job.State = "Completed"
			job.Percent = 100
			job.Message = "Job completed successfully"
			s.stats.JobsCompleted++
		}
	}
}
