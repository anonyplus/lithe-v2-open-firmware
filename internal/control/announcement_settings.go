package control

import (
	"encoding/json"
	"os"
)

const announcementSettingsPath = "/system/chrome/rw/announcement-audio.json"

func announcementSetting(field string) bool {
	switch field {
	case "volume_automation", "volume_aes67_mic", "volume_phone_ptt", "announcement_output":
		return true
	}
	return false
}

func loadAnnouncementSettings(path string) map[string]int {
	configured := make(map[string]int)
	if data, err := os.ReadFile(path); err == nil {
		var values map[string]int
		if json.Unmarshal(data, &values) == nil {
			for field, value := range values {
				spec := softwareFields[field]
				if announcementSetting(field) && value >= spec.Minimum && value <= spec.Maximum {
					configured[field] = value
				}
			}
		}
	}
	return configured
}

func saveAnnouncementSettings(path string, settings map[string]Setting, field string, value int) error {
	values := make(map[string]int)
	for name, s := range settings {
		if n, ok := s.Reported.(int); ok && announcementSetting(name) {
			values[name] = n
		}
	}
	values[field] = value
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
