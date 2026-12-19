package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestCreateProductionEnv(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	urls := map[string]string{"watersheep": "http://10.20.3.135:9005/actuator/info"}
	if err := st.CreateProductionEnv("0eu", urls); err != nil {
		t.Fatal(err)
	}
	e, err := st.GetEnvironment("0eu")
	if err != nil || e == nil {
		t.Fatalf("GetEnvironment: %v, %+v", err, e)
	}
	if e.Server != ServerProduction || e.Status != EnvActive {
		t.Fatalf("unexpected env: %+v", e)
	}
	if e.ProbeURLs["watersheep"] != urls["watersheep"] {
		t.Fatalf("probe urls not persisted: %+v", e.ProbeURLs)
	}

	// Duplicate name is rejected.
	if err := st.CreateProductionEnv("0eu", nil); err != ErrEnvExists {
		t.Fatalf("want ErrEnvExists, got %v", err)
	}
}

func TestUpdateProbeURLs(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.CreateProductionEnv("0eu", nil); err != nil {
		t.Fatal(err)
	}
	newURLs := map[string]string{
		"watersheep": "http://10.20.3.135:9005/actuator/info",
		"fisherman":  "http://10.20.3.135:8888/actuator/info",
		"wbo":        "https://0eu.pos-parkee.local/details.json",
	}
	if err := st.UpdateProbeURLs("0eu", newURLs); err != nil {
		t.Fatal(err)
	}
	e, _ := st.GetEnvironment("0eu")
	for k, v := range newURLs {
		if e.ProbeURLs[k] != v {
			t.Fatalf("probe url %q not updated: got %+v", k, e.ProbeURLs)
		}
	}

	// Updating an env that doesn't exist is an error.
	if err := st.UpdateProbeURLs("nope", newURLs); err == nil {
		t.Fatal("expected error for unknown env")
	}
}

func TestUpdateMinIOConfig(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.CreateProductionEnv("0eu", nil); err != nil {
		t.Fatal(err)
	}
	e, _ := st.GetEnvironment("0eu")
	if e.MinIOConfig != nil {
		t.Fatalf("expected nil MinIOConfig before any update, got %+v", e.MinIOConfig)
	}

	cfg := &MinIOConfig{Endpoint: "10.20.0.201:6014", AccessKey: "minioadmin", SecretKey: "minioadmin", UseSSL: false}
	if err := st.UpdateMinIOConfig("0eu", cfg); err != nil {
		t.Fatal(err)
	}
	e, _ = st.GetEnvironment("0eu")
	if e.MinIOConfig == nil || *e.MinIOConfig != *cfg {
		t.Fatalf("MinIOConfig not persisted correctly: got %+v, want %+v", e.MinIOConfig, cfg)
	}

	// Passing nil clears it.
	if err := st.UpdateMinIOConfig("0eu", nil); err != nil {
		t.Fatal(err)
	}
	e, _ = st.GetEnvironment("0eu")
	if e.MinIOConfig != nil {
		t.Fatalf("expected MinIOConfig cleared, got %+v", e.MinIOConfig)
	}

	// Updating an env that doesn't exist is an error.
	if err := st.UpdateMinIOConfig("nope", cfg); err == nil {
		t.Fatal("expected error for unknown env")
	}
}

func TestDeleteProductionEnv(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.CreateProductionEnv("0eu", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteProductionEnv("0eu"); err != nil {
		t.Fatal(err)
	}
	e, _ := st.GetEnvironment("0eu")
	if e != nil {
		t.Fatalf("env should be gone, got %+v", e)
	}

	// Deleting an env with booking history is refused.
	if err := st.CreateProductionEnv("0eu2", nil); err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUser("deluser", "Del User", RoleEngineering, "tmp12345678")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := st.CreateReservationWithDetails("0eu2", u.ID, u.Username, "A", "Team", "QA", "https://linear.app/x/y-1",
		now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteProductionEnv("0eu2"); err == nil {
		t.Fatal("expected delete to be refused due to booking history")
	}

	// Deleting an unknown env is an error.
	if err := st.DeleteProductionEnv("nope"); err == nil {
		t.Fatal("expected error for unknown env")
	}
}
