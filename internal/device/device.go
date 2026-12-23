// Package device reads the router's model and firmware the way the stock web
// page does: ubus call uci get on zwrt_common_info's common_config section.
package device

import (
	"encoding/json"
	"errors"
	"fmt"
)

// SupportedModel is the only model Backpocket runs on: the ZTE U60 Pro.
const SupportedModel = "MU5250"

// Runner runs a command and returns its combined output.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

// Info is the router's model ("MU5250") and firmware build
// ("BD_STDPLMU5250V1.0.0B02").
type Info struct {
	Model    string `json:"model"`
	Firmware string `json:"firmware"`
}

// Supported reports whether Backpocket supports this model.
func (i Info) Supported() bool { return i.Model == SupportedModel }

// Read asks ubus for the model and firmware.
func Read(r Runner) (Info, error) {
	out, err := r.Run("ubus", "call", "uci", "get", `{"config":"zwrt_common_info","section":"common_config"}`)
	if err != nil {
		return Info{}, fmt.Errorf("ubus uci get zwrt_common_info: %w", err)
	}
	var reply struct {
		Values struct {
			Model     string `json:"model_name"`
			Inner     string `json:"wa_inner_version"`
			Integrate string `json:"integrate_version"`
		} `json:"values"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil {
		return Info{}, fmt.Errorf("ubus uci get zwrt_common_info: unexpected reply: %w", err)
	}
	v := reply.Values
	info := Info{Model: v.Model, Firmware: v.Inner}
	if info.Firmware == "" {
		info.Firmware = v.Integrate
	}
	if info.Model == "" {
		return info, errors.New("ubus uci get zwrt_common_info: no model_name")
	}
	return info, nil
}
