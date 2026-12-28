// Package kafka reads topics of Kafka and Redpanda.
//
// Where to go on is saved by this product, per partition. The offsets of a consumer group are
// written too, after our own position was stored, so that Kafka tools can show the progress;
// they are never read.
//
// Positions are [run, number, 0]: run goes up with every start and number with every message.
// Offsets cannot be used, because after a topic got more partitions the newer message of a key
// can have the smaller offset. For the same reason the messages of all partitions are merged by
// their time, see merge.go.
package kafka

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	saslplain "github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
	"dcraft/platform/internal/netguard"
)

// tableSchema is the schema name under which topics appear.
const tableSchema = "kafka"

func init() { connect.RegisterSource("kafka", open) }

type options struct {
	client           []kgo.Opt
	topics           []*regexp.Regexp // which topics to offer; empty for all
	exact            []string         // topics that were named without * or ?
	registry         string
	registryUser     string
	registryPassword string
	registryTLS      *tls.Config
	fromEnd          bool
	perMessage       bool
	keyFields        map[string][]string
	keyText          bool
	valueText        bool
	debezium         bool
	leaveOut         map[string]bool
	group            string
	// For the messages of other systems, see other.go.
	loose    bool             // a value that is not JSON is text
	position []connect.Column // that identify a message when every message is a row
}

type source struct {
	o        *options
	cl       *kgo.Client
	adm      *kadm.Client
	registry *registry
}

func open(ctx context.Context, set connect.Settings) (connect.Source, error) {
	o, err := parse(set)
	if err != nil {
		return nil, err
	}
	for _, broker := range shape.Names(set.Str("brokers")) {
		host, port, err := net.SplitHostPort(broker)
		if err != nil {
			host, port = broker, "9092"
		}
		n, _ := strconv.Atoi(port)
		if err := connect.Reachable(ctx, host, n); err != nil {
			return nil, err
		}
	}
	s := &source{o: o}
	if s.registry, err = openRegistry(o); err != nil {
		return nil, err
	}
	if s.cl, err = kgo.NewClient(o.client...); err != nil {
		return nil, connect.Fatal(fmt.Errorf("the settings cannot be used: %w", err))
	}
	s.adm = kadm.NewClient(s.cl)
	return s, nil
}

// consumer opens a second client that reads from the given offsets.
func (s *source) consumer(at map[string]map[int32]kgo.Offset) (*kgo.Client, error) {
	cl, err := kgo.NewClient(append(slices.Clone(s.o.client), kgo.ConsumePartitions(at))...)
	if err != nil {
		return nil, connect.Fatal(fmt.Errorf("the settings cannot be used: %w", err))
	}
	return cl, nil
}

func (s *source) Close() error {
	s.cl.Close()
	return nil
}

func parse(set connect.Settings) (*options, error) {
	if err := set.Need("brokers"); err != nil {
		return nil, err
	}
	bad := func(text string, args ...any) (*options, error) { return nil, connect.Fatal(fmt.Errorf(text, args...)) }
	o := &options{registry: strings.TrimSpace(set.Str("registry_url")), registryUser: set.Str("registry_username"), registryPassword: set.Str("registry_password"),
		fromEnd: set.Str("start") == "only new messages", perMessage: set.Str("rows") == "one row per message",
		keyText: set.Str("key_format") == "text", valueText: set.Str("value_format") == "text",
		debezium: set.Bool("debezium", true), group: set.Str("group"), leaveOut: map[string]bool{}}
	if strings.Contains(o.registry, "@") {
		return bad("enter the user name of the schema registry in its own field, not in the address")
	}
	var err error
	if o.keyFields, err = shape.Keys("Key fields", set.Str("key_fields")); err != nil {
		return nil, connect.Fatal(err)
	}
	for _, line := range strings.Fields(strings.ReplaceAll(set.Str("leave_out"), ",", "\n")) {
		if strings.Count(line, "/") != 2 {
			return bad("messages to leave out must look like topic/partition/offset")
		}
		o.leaveOut[line] = true
	}
	for _, one := range shape.Names(strings.ReplaceAll(set.Str("topics"), "\n", ",")) {
		o.topics = append(o.topics, shape.Pattern(one))
		if !strings.ContainsAny(one, "*?") {
			o.exact = append(o.exact, one)
		}
	}
	secure, err := tlsConfig(set)
	if err != nil {
		return nil, err
	}
	o.registryTLS = secure
	o.client = []kgo.Opt{kgo.SeedBrokers(shape.Names(set.Str("brokers"))...), kgo.ClientID("connect"),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()), kgo.ConsumeResetOffset(kgo.NoResetOffset()), kgo.KeepControlRecords(),
		kgo.FetchMaxBytes(16 << 20), kgo.FetchMaxPartitionBytes(1 << 20), kgo.MaxConcurrentFetches(4),
		kgo.FetchMaxWait(500 * time.Millisecond), kgo.RetryTimeout(30 * time.Second), kgo.Dialer(dialer(set.Bool("tls", true), secure))}
	if set.Str("sign_in") == "user name and password" {
		if err := set.Need("username", "password"); err != nil {
			return nil, err
		}
		user, password := set.Str("username"), fmt.Sprint(set["password"])
		var how sasl.Mechanism
		switch set.Str("mechanism") {
		case "PLAIN":
			how = saslplain.Auth{User: user, Pass: password}.AsMechanism()
		case "SCRAM-SHA-256":
			how = scram.Auth{User: user, Pass: password}.AsSha256Mechanism()
		case "", "SCRAM-SHA-512":
			how = scram.Auth{User: user, Pass: password}.AsSha512Mechanism()
		default:
			return bad("the sign-in method must be PLAIN, SCRAM-SHA-256 or SCRAM-SHA-512")
		}
		o.client = append(o.client, kgo.SASL(how))
	}
	return o, nil
}

// dialer checks every address, also of the brokers that the first one names.
func dialer(encrypted bool, secure *tls.Config) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		conn, err := connect.Dial(ctx, network, address)
		if err != nil || !encrypted {
			return conn, err
		}
		own := secure.Clone()
		own.ServerName, _, _ = net.SplitHostPort(address)
		over := tls.Client(conn, own)
		if err := over.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return over, nil
	}
}

func tlsConfig(set connect.Settings) (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: !set.Bool("tls_verify", true)}
	if ca := set.Str("ca_certificate"); ca != "" {
		c.RootCAs = x509.NewCertPool()
		if !c.RootCAs.AppendCertsFromPEM([]byte(ca)) {
			return nil, connect.Fatal(errors.New("the CA certificate is not in PEM format"))
		}
	}
	cert, key := set.Str("client_certificate"), set.Str("client_key")
	if (cert == "") != (key == "") {
		return nil, connect.Fatal(errors.New("a client certificate needs both the certificate and its key"))
	}
	if cert != "" {
		pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
		if err != nil {
			return nil, connect.Fatal(errors.New("the client certificate and its key do not belong together or are not in PEM format"))
		}
		c.Certificates = []tls.Certificate{pair}
	}
	return c, nil
}

// explain says in plain words what Kafka refused.
func explain(doing string, err error) error {
	is := func(all ...error) bool {
		for _, one := range all {
			if errors.Is(err, one) {
				return true
			}
		}
		return false
	}
	var unknown *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var dns *net.DNSError
	var closed *kgo.ErrFirstReadEOF
	switch {
	case is(netguard.ErrInternal):
		return connect.Fatal(fmt.Errorf("could not %s: a broker is at an address that cannot be used, either one of yours or one that Kafka announces (advertised.listeners): %w", doing, netguard.ErrInternal))
	case is(kerr.SaslAuthenticationFailed):
		return connect.Fatal(errors.New("Kafka refused the user name or password"))
	case is(kerr.UnsupportedSaslMechanism, kerr.IllegalSaslState):
		return connect.Fatal(errors.New("Kafka does not accept this sign-in method. Choose another one"))
	case is(kerr.TopicAuthorizationFailed):
		return connect.Fatal(fmt.Errorf("Kafka does not allow this user to %s. Give it the rights Read and Describe on the topic", doing))
	case is(kerr.GroupAuthorizationFailed):
		return connect.Fatal(fmt.Errorf("Kafka does not allow this user to %s. Give it the rights Read and Describe on the consumer group, or leave the group empty", doing))
	case is(kerr.ClusterAuthorizationFailed):
		return connect.Fatal(fmt.Errorf("Kafka does not allow this user to %s", doing))
	case is(kerr.UnknownTopicOrPartition, kerr.UnknownTopicID):
		return connect.Fatal(fmt.Errorf("could not %s: the topic does not exist, or this user may not see it", doing))
	case is(kerr.OffsetOutOfRange):
		return connect.Lost(fmt.Errorf("could not %s: %s", doing, lostText))
	case errors.As(err, &unknown):
		return connect.Fatal(errors.New("the TLS certificate of a broker cannot be verified. Enter the CA certificate that signed it"))
	case errors.As(err, &record):
		return connect.Fatal(errors.New("the broker does not speak TLS on this port. Switch TLS off or use another port"))
	case errors.As(err, &closed): // not fatal: a broker that restarts does this too
		return fmt.Errorf("could not %s: a broker closed the connection at once. Check that TLS and the sign-in are set as this port expects them", doing)
	case errors.As(err, &dns):
		return fmt.Errorf("could not %s: the name %s cannot be found", doing, dns.Name)
	}
	return fmt.Errorf("could not %s: %w", doing, err)
}

const lostText = "messages were removed from the topic before they were read. Nothing was skipped. " +
	"Load this source again to go on with what is left, and keep messages longer in Kafka (retention.ms, retention.bytes)"
