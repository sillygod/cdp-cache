package mystorage

import (
	"encoding/json"
	"testing"
)

func TestConfigJSON(t *testing.T) {
	var config Config
	err := json.Unmarshal([]byte(`{"addr":"consul:8500","token":"t","key_prefix":"caddy_https"}`), &config)
	if err != nil {
		t.Fatal(err)
	}

	want := Config{Addr: "consul:8500", Token: "t", KeyPrefix: "caddy_https"}
	if config != want {
		t.Errorf("unmarshal: got %+v, want %+v", config, want)
	}

	out, err := json.Marshal(Config{Addr: "consul:8500"})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != `{"addr":"consul:8500"}` {
		t.Errorf("marshal: got %s", got)
	}

	out, err = json.Marshal(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != `{}` {
		t.Errorf("marshal of the zero config: got %s, want {}", got)
	}
}
