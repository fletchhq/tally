package main

import "testing"

func TestLoadConfig(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	cfg, err := loadConfig(env(map[string]string{"PORT": "9000"}))
	if err != nil || cfg.Provider != "fake" || cfg.Addr != "127.0.0.1:9000" || len(cfg.Secret) != 32 || !cfg.SyncCatalog {
		t.Fatalf("defaults = %+v, %v", cfg, err)
	}
	if _, err := loadConfig(env(map[string]string{"TALLY_PROVIDER": "stripe"})); err == nil {
		t.Fatal("a real provider started without APP_SECRET")
	}
	if _, err := loadConfig(env(map[string]string{"APP_SECRET": "short"})); err == nil {
		t.Fatal("a short APP_SECRET was accepted")
	}
	cfg, err = loadConfig(env(map[string]string{"FLETCH_ADDR": ":8443", "TALLY_PROVIDER": "paddle", "TALLY_SYNC_CATALOG": "0",
		"APP_SECRET": "0123456789abcdef0123456789abcdef"}))
	if err != nil || cfg.Addr != ":8443" || cfg.Provider != "paddle" || cfg.SyncCatalog {
		t.Fatalf("paddle config = %+v, %v", cfg, err)
	}
	if _, err := Build(t.Context(), Config{Provider: "paddle", Database: ":memory:", Secret: cfg.Secret}); err == nil {
		t.Fatal("Build accepted paddle without keys")
	}
}
