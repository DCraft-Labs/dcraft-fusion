// cdc-sink-go: consumes the CDC tasks cdc-worker-rust writes to Redis streams and applies them to Iceberg tables
// with REAL upserts and deletes (merge-on-read: data files + equality-delete files in one atomic commit).
// Redis entries are acknowledged only after the commit that contains them -- this is what makes the worker's
// end-to-end checkpoint (CDC_E2E_CHECKPOINT=1) lossless.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

type Config struct {
	RedisURL     string
	Group        string
	BatchEvents  int
	MaxWait      time.Duration
	StreamPrefix string // per-connection stream prefix (STREAM_PREFIX); sink connections use fusion:sink:stream: to stay isolated from the python transform-worker
	ActiveSet    string // set of active connections (ACTIVE_SET)
	CatalogURI   string
	Buckets      int
	PrepWorkers  int
	Snapshot     bool          // initial load runs concurrently with CDC (SINK_SNAPSHOT=1): guard against stale snapshot rows
	StepTimeout  time.Duration // a prepare/commit step that exceeds this is cancelled and retried (hung object-store request)
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func envInt(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return d
}

func loadConfig() Config {
	return Config{
		RedisURL:     env("REDIS_URL", "redis://localhost:6380/0"),
		Group:        env("SINK_GROUP", "transform-workers"),
		BatchEvents:  envInt("SINK_BATCH_EVENTS", 20000),
		StreamPrefix: env("STREAM_PREFIX", "fusion:transforms:stream:"),
		ActiveSet:    env("ACTIVE_SET", "fusion:transforms:active_connections"),
		MaxWait:      time.Duration(envInt("SINK_MAX_WAIT_MS", 1000)) * time.Millisecond,
		CatalogURI:   env("CATALOG_URI", "http://localhost:19120/iceberg/"),
		Buckets:      envInt("SINK_BUCKETS", 16),
		PrepWorkers:  envInt("SINK_PREP_WORKERS", 3),
		Snapshot:     env("SINK_SNAPSHOT", "") == "1",
		StepTimeout:  time.Duration(envInt("SINK_STEP_TIMEOUT_S", 60)) * time.Second,
	}
}

var (
	totEvents, totCommits, totCommitNs atomic.Int64
	phaseNs                            [10]atomic.Int64 // 0 read-wait 1 parse+guard 2 send-wait 3 convert 4 transform 5 write-files 6 commit-wait(done) 7 commit 8 ack
	phaseN                             [10]atomic.Int64
	inPrepare, inCommit                atomic.Int64
	heapDumped                         bool
)

func main() {
	if err := hideSecrets(); err != nil {
		log.Fatal(err)
	}
	cfg := loadConfig()
	ctx := context.Background()
	var rl syscall.Rlimit // partitioned writers + multipart uploads open many sockets/files: use the full hard limit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl) == nil && rl.Cur < rl.Max {
		rl.Cur = rl.Max
		_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rl)
	}
	// the sink allocates short-lived Arrow/JSON buffers at a high rate: trade memory for far fewer GC cycles
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(envInt("SINK_GOGC", 400))
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(int64(envInt("SINK_MEM_LIMIT_MB", 6144)) << 20)
	}
	if p := os.Getenv("SINK_CPUPROFILE"); p != "" { // profiling aid: CPU profile written on SIGTERM
		f, err := os.Create(p)
		if err == nil && pprof.StartCPUProfile(f) == nil {
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
			go func() { <-sig; pprof.StopCPUProfile(); f.Close(); os.Exit(0) }()
		}
	}
	opt, err := redisOptions(cfg.RedisURL)
	if err != nil {
		log.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	cp := newControlPlane()
	if cp == nil {
		log.Print("CONTROL_PLANE_URL is not set: writing to CATALOG_URI, without alerts, and without event format 2 schemas")
	}
	host, _ := os.Hostname()
	consumer := fmt.Sprintf("sink-%s-%d", host, os.Getpid())
	log.Printf("cdc-sink-go starting: group=%s consumer=%s batch=%d events / %v wait", cfg.Group, consumer, cfg.BatchEvents, cfg.MaxWait)

	go func() { // throughput log
		var last int64
		t := time.NewTicker(5 * time.Second)
		for range t.C {
			n := totEvents.Load()
			c := totCommits.Load()
			avg := time.Duration(0)
			if c > 0 {
				avg = time.Duration(totCommitNs.Load() / c)
			}
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if hp := os.Getenv("SINK_HEAPPROF"); hp != "" && ms.HeapAlloc > 3<<30 && !heapDumped { // debugging aid
				heapDumped = true
				if f, err := os.Create(hp); err == nil {
					_ = pprof.Lookup("heap").WriteTo(f, 0)
					f.Close()
				}
			}
			var ph strings.Builder
			for i, nm := range []string{"readwait", "parse", "sendwait", "convert", "transform", "write", "donewait", "commit", "ack"} {
				if n := phaseN[i].Load(); n > 0 {
					fmt.Fprintf(&ph, " %s=%dms", nm, phaseNs[i].Load()/n/1e6)
				}
			}
			log.Printf("[PHASE] avg per job:%s", ph.String())
			log.Printf("[SINK] %d events applied (%.0f/s over 5s), %d commits, avg commit %v | heap %dMB sys %dMB gc=%d gccpu=%.0f%% jobs prep=%d commit=%d",
				n, float64(n-last)/5, c, avg.Round(time.Millisecond), ms.HeapAlloc>>20, ms.Sys>>20, ms.NumGC, ms.GCCPUFraction*100, inPrepare.Load(), inCommit.Load())
			last = n
		}
	}()

	go servePreviews(ctx, rdb)
	running := map[string]bool{}
	for {
		conns, err := rdb.SMembers(ctx, cfg.ActiveSet).Result()
		if err != nil {
			log.Printf("discover connections: %v", err)
		}
		for _, c := range conns {
			if !running[c] {
				running[c] = true
				log.Printf("serving connection %s", c)
				go runConnection(ctx, rdb, cfg, cp, consumer, c)
			}
		}
		time.Sleep(2 * time.Second)
	}
}

func phase(i int, t0 time.Time) {
	phaseNs[i].Add(int64(time.Since(t0)))
	phaseN[i].Add(1)
}
