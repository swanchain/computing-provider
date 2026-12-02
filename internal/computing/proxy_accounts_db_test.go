package computing

import (
	"reflect"
	"testing"
	"time"

	"github.com/swanchain/computing-provider-v2/internal/db"
)

// The per-model reads must stay on the proxy's own keys: neighbouring
// endpoints sort right next to them, and one differing only where LIKE saw
// a wildcard ("_") used to need a second check to keep out.
func TestPerModelKeysAndTokens24h(t *testing.T) {
	db.InitDb(t.TempDir())
	database := db.NewDbService()
	if err := database.AutoMigrate(&BackendUsageSample{}); err != nil {
		t.Fatal(err)
	}
	if !database.Migrator().HasIndex(&BackendUsageSample{}, backendCounterIndex) {
		t.Fatal("counter index missing")
	}
	ep := "http://127.0.0.1:8318"
	now := time.Now()
	add := func(key string, at time.Time, prompt, gen float64) {
		if err := database.Create(&BackendUsageSample{Endpoint: key, Time: at, Prompt: prompt, Generated: gen}).Error; err != nil {
			t.Fatal(err)
		}
	}
	add(ep, now.Add(-time.Hour), 1, 1)                         // whole-endpoint counter
	add("http://127.0.0.1:83180#m", now.Add(-time.Hour), 1, 1) // another port
	add("http://127_0.0.1:8318#m", now.Add(-time.Hour), 1, 1)  // LIKE wildcard lookalike
	add(ep+"#b", now.Add(-48*time.Hour), 0, 0)                 // outside the day
	add(ep+"#b", now.Add(-2*time.Hour), 100, 10)
	add(ep+"#b", now.Add(-time.Hour), 150, 30)
	add(ep+"#a", now.Add(-2*time.Hour), 10, 1)
	add(ep+"#a", now.Add(-time.Hour), 20, 3)

	keys, err := perModelKeys(database, ep)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{ep + "#a", ep + "#b"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	if keys, _ := perModelKeys(database, "http://localhost:30000"); len(keys) != 0 {
		t.Fatalf("unknown endpoint has keys %v", keys)
	}

	in, out, measured, _ := proxyTokens24h(ep, nil)
	if !measured || in != 60 || out != 22 {
		t.Fatalf("24h = in %d out %d measured %v, want 60/22/true", in, out, measured)
	}

	s := &BackendUsageSampler{queueStart: map[string]time.Time{}}
	if !s.knownProxy(ep) || s.knownProxy("http://localhost:30000") || s.knownProxy("http://127.0.0.1:831") {
		t.Fatal("knownProxy must match exactly the endpoints with per-model samples")
	}
}
