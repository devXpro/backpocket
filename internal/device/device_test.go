package device

import (
	"errors"
	"strings"
	"testing"
)

type ubus struct {
	reply string
	err   error
	calls []string
}

func (u *ubus) Run(name string, args ...string) (string, error) {
	u.calls = append(u.calls, name+" "+strings.Join(args, " "))
	return u.reply, u.err
}

// The reply as the B02 firmware gives it (etc/config/zwrt_common_info in the dump).
const b02 = `{"values":{".anonymous":false,".type":"zstatic_common_config",".name":"common_config","manufacturer":"ZTE",
"hardware_version":"MU5250_HW1.0","wa_inner_version":"BD_STDPLMU5250V1.0.0B02","model_name":"MU5250",
"integrate_version":"STD_PL_MU5250V1.0.0B02","device_market_name":"U60 Pro"}}`

func TestRead(t *testing.T) {
	u := &ubus{reply: b02}
	info, err := Read(u)
	if err != nil || info.Model != "MU5250" || info.Firmware != "BD_STDPLMU5250V1.0.0B02" || !info.Supported() {
		t.Fatalf("Read = %+v, %v", info, err)
	}
	if want := `ubus call uci get {"config":"zwrt_common_info","section":"common_config"}`; u.calls[0] != want {
		t.Errorf("call %q, want %q", u.calls[0], want)
	}
	u.reply = `{"values":{"model_name":"MU5252","integrate_version":"X_B20"}}`
	if info, err := Read(u); err != nil || info.Supported() || info.Firmware != "X_B20" {
		t.Errorf("another model: %+v, %v", info, err)
	}
	for _, bad := range []*ubus{{err: errors.New("exit status 4")}, {reply: "Command failed"}, {reply: `{"values":{}}`}} {
		if _, err := Read(bad); err == nil {
			t.Errorf("reply %q (err %v) must fail", bad.reply, bad.err)
		}
	}
}
