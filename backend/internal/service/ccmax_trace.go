package service

import (
	"context"
	"encoding/json"
	"errors"
)

type CCMAXTraceSettings struct {
	Enabled    bool   `json:"enabled"`
	Visibility string `json:"visibility"`
}

const ccmaxTraceSettingKey = "ccmax_trace_settings"

func (s *SettingService) GetCCMAXTraceSettings(ctx context.Context) (CCMAXTraceSettings, error) {
	v := CCMAXTraceSettings{Visibility: "admin"}
	raw, err := s.settingRepo.GetValue(ctx, ccmaxTraceSettingKey)
	if errors.Is(err, ErrSettingNotFound) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	if err = json.Unmarshal([]byte(raw), &v); err != nil {
		return CCMAXTraceSettings{}, err
	}
	if v.Visibility != "admin" && v.Visibility != "all" {
		return CCMAXTraceSettings{}, errors.New("invalid trace visibility")
	}
	return v, nil
}

func (s *SettingService) SetCCMAXTraceSettings(ctx context.Context, v CCMAXTraceSettings) error {
	if v.Visibility != "admin" && v.Visibility != "all" {
		return errors.New("invalid trace visibility")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.settingRepo.Set(ctx, ccmaxTraceSettingKey, string(raw))
}
