package outside

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/worker"
)

// redisSystem deletes a person from a Redis that somebody uses as a cache or as the online store of Feast.
type redisSystem struct {
	client  redis.UniversalClient
	place   *place
	project string // of Feast
}

const (
	atOnce    = 500
	whoMark   = "{person}"
	feastType = "feast"
)

func openRedis(ctx context.Context, p *place) (system, error) {
	s := p.Settings
	if err := s.Need("host"); err != nil {
		return nil, err
	}
	if len(p.Items) == 0 {
		return nil, errNoItems
	}
	host, port := s.Str("host"), s.Int("port", 6379)
	if err := connect.Reachable(ctx, host, port); err != nil {
		return nil, err
	}
	password, _ := s["password"].(string)
	o := &redis.UniversalOptions{Addrs: []string{net.JoinHostPort(host, strconv.Itoa(port))}, Username: s.Str("username"), Password: password, DB: s.Int("database", 0),
		Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			return connect.Dial(ctx, network, address)
		},
		ClientName: "dcraft-erase", DialTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: time.Minute, PoolSize: 4, ContextTimeoutEnabled: true}
	if s.Bool("tls", false) {
		o.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
		if ca := s.Str("ca_certificate"); ca != "" {
			o.TLSConfig.RootCAs = x509.NewCertPool()
			if !o.TLSConfig.RootCAs.AppendCertsFromPEM([]byte(ca)) {
				return nil, worker.Permanent(errors.New("the CA certificate is not in PEM format"))
			}
		}
		secure, plain := o.TLSConfig, o.Dialer
		o.Dialer = func(ctx context.Context, network, address string) (net.Conn, error) {
			raw, err := plain(ctx, network, address)
			if err != nil {
				return nil, err
			}
			over := tls.Client(raw, secure)
			if err := over.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				return nil, err
			}
			return over, nil
		}
	}
	r := &redisSystem{place: p}
	if s.Bool("cluster", false) {
		r.client = redis.NewClusterClient(o.Cluster()) // it names further addresses, and Dial checks each of them
	} else {
		r.client = redis.NewClient(o.Simple())
	}
	if p.Way == feastType {
		if r.project = s.Str("project"); r.project == "" {
			return nil, worker.Permanent(errors.New("the name of the Feast project is missing"))
		}
	}
	return r, nil
}

func (r *redisSystem) Close() error { return r.client.Close() }

func (r *redisSystem) explain(err error) error {
	var said redis.Error
	if errors.As(err, &said) {
		word, _, _ := strings.Cut(said.Error(), " ")
		err = fmt.Errorf("Redis answered %s", word) // the rest may name a key
		if word == "NOAUTH" || word == "WRONGPASS" || word == "NOPERM" || word == "WRONGTYPE" {
			return worker.Permanent(err)
		}
	}
	return err
}

func (r *redisSystem) Check(ctx context.Context) (*report, error) {
	if err := r.client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("sign in to Redis: %w", r.explain(err))
	}
	for _, i := range r.place.Items {
		if err := check(i, r.place.Way); err != nil {
			return nil, worker.Permanent(err)
		}
	}
	return &report{Parts: []part{}, Notes: []string{"Snapshots and replicas of this Redis hold what it held before, until they are written again"}}, nil
}

func check(i item, way string) error {
	switch {
	case i.Name == "":
		return errors.New("a name is missing")
	case way == feastType:
		return nil
	case i.Type == "key" && strings.Count(i.Name, whoMark) != 1:
		return fmt.Errorf("the key %q must have %s once, where the person's ID stands", i.Name, whoMark)
	case i.Type != "key" && i.Type != "hash" && i.Type != "set" && i.Type != "sorted set":
		return fmt.Errorf("%q is not one of key, hash, set and sorted set", i.Type)
	case i.Type != "key" && strings.Contains(i.Name, whoMark):
		return fmt.Errorf("%s: name keys that hold the person in their name as the type key", i.Name)
	}
	return nil
}

func (r *redisSystem) Look(ctx context.Context, who erase.Person) (*report, error) {
	return r.run(ctx, who, false)
}
func (r *redisSystem) Erase(ctx context.Context, who erase.Person) (*report, error) {
	return r.run(ctx, who, true)
}

func (r *redisSystem) run(ctx context.Context, who erase.Person, remove bool) (*report, error) {
	out := &report{}
	for _, i := range r.place.Items {
		if err := check(i, r.place.Way); err != nil {
			return nil, worker.Permanent(err)
		}
		var n int64
		var err error
		p := part{Name: i.Name, Effect: "delete", How: i.Type}
		switch {
		case r.place.Way == feastType:
			p.How = "entity " + i.Name
			n, err = r.keys(ctx, "*"+glob(r.project), remove, func(key string) bool { return r.feastKey(key, i.Name, who) })
		case i.Type == "key":
			before, after, _ := strings.Cut(i.Name, whoMark)
			shape := regexp.MustCompile(`(?s)^` + starred(before) + `(.+?)` + starred(after) + `$`)
			n, err = r.keys(ctx, glob2(before)+"*"+glob2(after), remove, func(key string) bool { return holds(shape, key, who) })
		default:
			n, err = r.members(ctx, i, remove, who)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", i.Name, r.explain(err))
		}
		p.Rows = n
		out.add(p)
	}
	if remove {
		out.Left = 0 // the look that follows has to confirm it
	}
	return out, nil
}

// glob writes a text for MATCH so that it means only itself; glob2 leaves * as it is.
func glob(text string) string {
	return regexp.MustCompile(`[\\*?\[\]^]`).ReplaceAllString(text, `\$0`)
}

func glob2(text string) string { return regexp.MustCompile(`[\\?\[\]^]`).ReplaceAllString(text, `\$0`) }

func starred(text string) string {
	return strings.ReplaceAll(regexp.QuoteMeta(text), `\*`, `.*?`)
}

// holds tries every place where the person can stand: with * around it there is more than one.
func holds(shape *regexp.Regexp, key string, who erase.Person) bool {
	m := shape.FindStringSubmatch(key)
	if m == nil {
		return false
	}
	if isPerson(who, m[1]) {
		return true
	}
	low := strings.ToLower(key)
	for _, v := range who.Values() { // the shortest match above can be too short: user:{person}:* with a colon in the ID
		if at := strings.Index(low, v); at >= 0 && len(low) == len(key) {
			exact := strings.Replace(shape.String(), `(.+?)`, regexp.QuoteMeta(key[at:at+len(v)]), 1)
			if regexp.MustCompile(exact).MatchString(key) {
				return true
			}
		}
	}
	return false
}

// keys walks over the keys of every server of the installation and deletes those that are the person's.
func (r *redisSystem) keys(ctx context.Context, match string, remove bool, mine func(string) bool) (total int64, err error) {
	walk := func(ctx context.Context, c redis.Cmdable) (n int64, err error) {
		var cursor uint64
		for {
			found, next, err := c.Scan(ctx, cursor, match, 1000).Result()
			if err != nil {
				return n, err
			}
			for _, key := range found {
				if !mine(key) {
					continue
				}
				n++
				if remove {
					if err := r.client.Unlink(ctx, key).Err(); err != nil {
						return n, err
					}
				}
			}
			if cursor = next; cursor == 0 {
				return n, nil
			}
		}
	}
	cluster, ok := r.client.(*redis.ClusterClient)
	if !ok {
		return walk(ctx, r.client)
	}
	counts := make(chan int64, 1000)
	err = cluster.ForEachMaster(ctx, func(ctx context.Context, c *redis.Client) error {
		n, err := walk(ctx, c)
		counts <- n
		return err
	})
	close(counts)
	for n := range counts {
		total += n
	}
	return total, err
}

// members does the same with the fields of a hash or the members of a set.
func (r *redisSystem) members(ctx context.Context, i item, remove bool, who erase.Person) (n int64, err error) {
	var cursor uint64
	for {
		var found []string
		step := 1
		switch i.Type {
		case "hash":
			found, cursor, err = r.client.HScan(ctx, i.Name, cursor, "", 1000).Result()
			step = 2
		case "set":
			found, cursor, err = r.client.SScan(ctx, i.Name, cursor, "", 1000).Result()
		default:
			found, cursor, err = r.client.ZScan(ctx, i.Name, cursor, "", 1000).Result()
			step = 2
		}
		if err != nil {
			return n, err
		}
		var mine []any
		for at := 0; at < len(found); at += step {
			if isPerson(who, found[at]) {
				mine = append(mine, found[at])
			}
		}
		n += int64(len(mine))
		if remove && len(mine) > 0 {
			switch i.Type {
			case "hash":
				names := make([]string, len(mine))
				for at, v := range mine {
					names[at] = v.(string)
				}
				err = r.client.HDel(ctx, i.Name, names...).Err()
			case "set":
				err = r.client.SRem(ctx, i.Name, mine...).Err()
			default:
				err = r.client.ZRem(ctx, i.Name, mine...).Err()
			}
			if err != nil {
				return n, err
			}
		}
		if cursor == 0 {
			return n, nil
		}
	}
}

// Types of values in the keys of Feast (protos/feast/types/Value.proto).
const (
	feastBytes  = 1
	feastString = 2
	feastInt32  = 3
	feastInt64  = 4
	feastUUID   = 36
	feastTimeID = 37
)

// feastKey reads a key of Feast's online store in Redis (sdk/python/feast/infra/key_encoding_utils.py, version 3): the
// number of join keys, their names, their values, and then the project without anything between them.
func (r *redisSystem) feastKey(key, joinKey string, who erase.Person) bool {
	if rest, ok := strings.CutPrefix(key, "seq:"+r.project+":"); ok { // values over time: seq:<project>:<view>:<key>
		if _, after, ok := strings.Cut(rest, ":"); ok {
			key = after
		}
	}
	raw := []byte(key)
	number := func() (int, bool) {
		if len(raw) < 4 {
			return 0, false
		}
		n := binary.LittleEndian.Uint32(raw)
		raw = raw[4:]
		return int(n), n < 1<<20
	}
	take := func() (kind int, value []byte, ok bool) {
		if kind, ok = number(); !ok {
			return
		}
		n, ok := number()
		if !ok || n > len(raw) {
			return 0, nil, false
		}
		value, raw = raw[:n], raw[n:]
		return kind, value, true
	}
	count, ok := number()
	if !ok || count < 1 || count > 100 {
		return false
	}
	at := -1
	for i := range count {
		kind, name, ok := take()
		if !ok || kind != feastString {
			return false
		}
		if string(name) == joinKey {
			at = i
		}
	}
	mine := false
	for i := range count {
		kind, value, ok := take()
		if !ok {
			return false
		}
		if i != at {
			continue
		}
		switch {
		case kind == feastString || kind == feastUUID || kind == feastTimeID:
			mine = isPerson(who, string(value))
		case kind == feastInt32 && len(value) == 4:
			mine = isPerson(who, int64(int32(binary.LittleEndian.Uint32(value))))
		case kind == feastInt64 && len(value) == 8:
			mine = isPerson(who, int64(binary.LittleEndian.Uint64(value)))
		case kind == feastBytes:
			mine = isPerson(who, value)
		}
	}
	return mine && string(raw) == r.project
}
