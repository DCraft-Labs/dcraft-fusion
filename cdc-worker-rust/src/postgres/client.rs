// A small PostgreSQL client: queries in text form, and the replication stream.
//
// The usual client libraries do not offer the replication protocol, so this one builds on
// `postgres-protocol`, which reads and writes the messages.
use crate::position::SourceError;
use crate::sources::SourceAssignment;
use crate::tls::{TlsMode, TlsSettings};
use bytes::{Bytes, BytesMut};
use fallible_iterator::FallibleIterator;
use postgres_protocol::authentication::md5_hash;
use postgres_protocol::authentication::sasl::{ChannelBinding, ScramSha256, SCRAM_SHA_256};
use postgres_protocol::message::backend::{ErrorResponseBody, Header, Message};
use postgres_protocol::message::frontend;
use rustls::pki_types::ServerName;
use rustls::{ClientConnection, StreamOwned};
use socket2::{SockRef, TcpKeepalive};
use std::io::{ErrorKind, Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

/// How often a waiting read looks whether it should end.
const POLL: Duration = Duration::from_millis(200);
const CONNECT_TIMEOUT: Duration = Duration::from_secs(15);
const LOGIN_TIMEOUT: Duration = Duration::from_secs(30);
const COPY_BOTH_RESPONSE: u8 = b'W';
/// A server that answers faster than this is near.
const NEAR: Duration = Duration::from_millis(2);
/// How much a near server may send before this end has read it. Linux takes twice the number.
const NEAR_BUFFER: usize = 32 << 10;

/// How to reach the source.
pub struct Server {
    /// The name in its certificate. With an SSH tunnel it is not where to connect to.
    host: String,
    /// This end of its SSH tunnel.
    tunnel: Option<SocketAddr>,
    port: u16,
    user: String,
    password: String,
    database: String,
    application: String,
    tls: TlsSettings,
}

/// PostgreSQL sends every change as a packet of its own while there is room for it, and one processor then does little
/// else than sending. With little room it puts many changes into one packet. That made the log twice as fast. Far away
/// a small buffer would mean waiting for every answer, so there the system chooses the size.
fn little_room(tcp: &TcpStream, answered: Duration) -> std::io::Result<()> {
    if answered < NEAR {
        SockRef::from(tcp).set_recv_buffer_size(NEAR_BUFFER)?;
    }
    Ok(())
}

/// The connection, and how long the server took to answer.
fn dial(addresses: &[SocketAddr]) -> std::io::Result<(TcpStream, Duration)> {
    let mut last = std::io::Error::new(ErrorKind::NotFound, "the host name has no address");
    for address in addresses {
        let begin = Instant::now();
        match TcpStream::connect_timeout(address, CONNECT_TIMEOUT) {
            Ok(tcp) => {
                let answered = begin.elapsed();
                tcp.set_nodelay(true)?;
                tcp.set_read_timeout(Some(LOGIN_TIMEOUT))?;
                tcp.set_write_timeout(Some(Duration::from_secs(60)))?;
                let keepalive = TcpKeepalive::new().with_time(Duration::from_secs(30)).with_interval(Duration::from_secs(10));
                SockRef::from(&tcp).set_tcp_keepalive(&keepalive)?;
                return Ok((tcp, answered));
            }
            Err(e) => last = e,
        }
    }
    Err(last)
}

impl Server {
    pub fn new(source: &SourceAssignment, application: &str) -> Result<Self, SourceError> {
        Ok(Self {
            host: source.host.clone(),
            tunnel: source.tunnel.as_ref().map(|t| SocketAddr::from(([127, 0, 0, 1], t.port))),
            port: source.port,
            user: source.username.clone(),
            password: source.password.clone(),
            database: source.database_name.clone(),
            application: application.to_string(),
            tls: TlsSettings::new(source)?,
        })
    }

    /// A connection for queries. Waiting for an answer ends when `stop` is set.
    pub fn connect(&self, stop: &Arc<AtomicBool>) -> Result<Client, SourceError> {
        self.open(false, stop)
    }

    /// A connection that also takes replication commands.
    pub fn connect_for_log(&self, stop: &Arc<AtomicBool>) -> Result<Client, SourceError> {
        self.open(true, stop)
    }

    fn open(&self, replication: bool, stop: &Arc<AtomicBool>) -> Result<Client, SourceError> {
        let addresses = match self.tunnel {
            Some(end) => vec![end],
            None => crate::netguard::resolve(&self.host, self.port)?,
        };
        let (tcp, answered) = dial(&addresses).map_err(|e| SourceError::Retry(format!("connect: {e}")))?;
        if replication && self.tunnel.is_none() {
            little_room(&tcp, answered).map_err(|e| lost("connect", e))?;
        }
        let socket = if self.tls.mode == TlsMode::Disable { Socket::Plain(tcp) } else { self.encrypt(tcp)? };
        let mut client = Client { socket, received: BytesMut::with_capacity(64 << 10), chunk: vec![0; 64 << 10], stop: stop.clone() };
        client.socket.tcp().set_read_timeout(Some(POLL)).map_err(|e| lost("connect", e))?;
        self.login(&mut client, replication)?;
        Ok(client)
    }

    fn encrypt(&self, mut tcp: TcpStream) -> Result<Socket, SourceError> {
        let mut out = BytesMut::new();
        frontend::ssl_request(&mut out);
        let mut answer = [0];
        // Reads exactly one byte: anything sent after it in plain text would not be from the server.
        tcp.write_all(&out).and_then(|()| tcp.read_exact(&mut answer)).map_err(|e| lost("ask for TLS", e))?;
        match answer[0] {
            b'S' => {}
            b'N' if self.tls.mode == TlsMode::Prefer => return Ok(Socket::Plain(tcp)),
            b'N' => return Err(SourceError::Stop("the server does not offer TLS, which this source asks for".to_string())),
            _ => return Err(SourceError::Retry("the server did not answer the request for TLS".to_string())),
        }
        let name = ServerName::try_from(self.host.clone()).map_err(|_| SourceError::Stop("the host is not a valid name for TLS".to_string()))?;
        let mut tls = ClientConnection::new(Arc::new(self.tls.client_config()?), name).map_err(|e| SourceError::Stop(format!("TLS: {e}")))?;
        while tls.is_handshaking() {
            tls.complete_io(&mut tcp).map_err(|e| match e.kind() {
                ErrorKind::InvalidData => SourceError::Stop(format!("the TLS connection was refused: {e}")),
                _ => lost("TLS", e),
            })?;
        }
        Ok(Socket::Tls(Box::new(StreamOwned::new(tls, tcp))))
    }

    fn login(&self, client: &mut Client, replication: bool) -> Result<(), SourceError> {
        let mut settings = vec![
            ("user", self.user.as_str()),
            ("database", self.database.as_str()),
            ("application_name", self.application.as_str()),
            ("client_encoding", "UTF8"),
            // One way of writing values, whatever the server is set to
            ("DateStyle", "ISO, YMD"),
            ("IntervalStyle", "postgres"),
            ("TimeZone", "UTC"),
            ("bytea_output", "hex"),
            ("extra_float_digits", "3"),
            ("standard_conforming_strings", "on"),
            // Rows hidden from this user must be an error, not a gap in the copy.
            ("row_security", "off"),
            ("statement_timeout", "0"),
            ("idle_in_transaction_session_timeout", "0"),
        ];
        if replication {
            settings.push(("replication", "database"));
        }
        let mut out = BytesMut::new();
        frontend::startup_message(settings, &mut out).map_err(|e| SourceError::Stop(format!("log in: {e}")))?;
        client.send(&out)?;
        let deadline = Some(Instant::now() + LOGIN_TIMEOUT);
        let mut scram: Option<ScramSha256> = None;
        loop {
            let mut out = BytesMut::new();
            let refused = |e: std::io::Error| SourceError::Stop(format!("log in: {e}"));
            match client.message(deadline)?.ok_or_else(|| SourceError::Retry("log in: the server does not answer".to_string()))? {
                Message::AuthenticationOk => {}
                Message::AuthenticationCleartextPassword => {
                    if !matches!(client.socket, Socket::Tls(_)) {
                        return Err(SourceError::Stop("the server asks for the password in readable form over a connection without TLS. Turn on TLS or scram-sha-256".to_string()));
                    }
                    frontend::password_message(self.password.as_bytes(), &mut out).map_err(refused)?;
                }
                Message::AuthenticationMd5Password(body) => {
                    let hash = md5_hash(self.user.as_bytes(), self.password.as_bytes(), body.salt());
                    frontend::password_message(hash.as_bytes(), &mut out).map_err(refused)?;
                }
                Message::AuthenticationSasl(body) => {
                    if !body.mechanisms().any(|m| Ok(m == SCRAM_SHA_256)).map_err(refused)? {
                        return Err(SourceError::Stop("the server offers no way to log in that this worker knows (scram-sha-256, md5)".to_string()));
                    }
                    let exchange = ScramSha256::new(self.password.as_bytes(), ChannelBinding::unsupported());
                    frontend::sasl_initial_response(SCRAM_SHA_256, exchange.message(), &mut out).map_err(refused)?;
                    scram = Some(exchange);
                }
                Message::AuthenticationSaslContinue(body) => {
                    let exchange = scram.as_mut().ok_or_else(|| SourceError::Stop("log in: unexpected answer".to_string()))?;
                    exchange.update(body.data()).map_err(refused)?;
                    frontend::sasl_response(exchange.message(), &mut out).map_err(refused)?;
                }
                Message::AuthenticationSaslFinal(body) => {
                    let exchange = scram.as_mut().ok_or_else(|| SourceError::Stop("log in: unexpected answer".to_string()))?;
                    exchange.finish(body.data()).map_err(refused)?;
                }
                Message::ErrorResponse(body) => return Err(server_error("log in", &body)),
                Message::ReadyForQuery(_) => return Ok(()),
                Message::BackendKeyData(_) | Message::ParameterStatus(_) | Message::NoticeResponse(_) => {}
                _ => return Err(SourceError::Stop("the server asks for a way to log in that this worker does not know".to_string())),
            }
            if !out.is_empty() {
                client.send(&out)?;
            }
        }
    }
}

enum Socket {
    Plain(TcpStream),
    Tls(Box<StreamOwned<ClientConnection, TcpStream>>),
}

impl Socket {
    fn tcp(&self) -> &TcpStream {
        match self {
            Socket::Plain(tcp) => tcp,
            Socket::Tls(tls) => &tls.sock,
        }
    }

    fn read(&mut self, buffer: &mut [u8]) -> std::io::Result<usize> {
        match self {
            Socket::Plain(tcp) => tcp.read(buffer),
            Socket::Tls(tls) => tls.read(buffer),
        }
    }

    fn write(&mut self, bytes: &[u8]) -> std::io::Result<()> {
        match self {
            Socket::Plain(tcp) => tcp.write_all(bytes),
            Socket::Tls(tls) => tls.write_all(bytes).and_then(|()| tls.flush()),
        }
    }
}

enum Frame {
    Message(Message),
    CopyBoth,
}

/// One row of an answer: the text of each value, None for NULL.
pub type TextRow<'a> = Vec<Option<&'a str>>;

pub struct Client {
    socket: Socket,
    received: BytesMut,
    chunk: Vec<u8>,
    stop: Arc<AtomicBool>,
}

impl Client {
    fn send(&mut self, bytes: &[u8]) -> Result<(), SourceError> {
        self.socket.write(bytes).map_err(|e| lost("send", e))
    }

    /// The next message, or None when the deadline passed.
    fn frame(&mut self, deadline: Option<Instant>) -> Result<Option<Frame>, SourceError> {
        let damaged = |e: std::io::Error| SourceError::Retry(format!("the server sent something unreadable: {e}"));
        loop {
            if let Some(header) = Header::parse(&self.received).map_err(damaged)? {
                let length = header.len() as usize + 1;
                if self.received.len() >= length {
                    if header.tag() == COPY_BOTH_RESPONSE {
                        let _ = self.received.split_to(length); // only lists column formats, which are text
                        return Ok(Some(Frame::CopyBoth));
                    }
                    if let Some(message) = Message::parse(&mut self.received).map_err(damaged)? {
                        return Ok(Some(Frame::Message(message)));
                    }
                }
            }
            match self.socket.read(&mut self.chunk) {
                Ok(0) => return Err(SourceError::Retry("the server closed the connection".to_string())),
                Ok(n) => self.received.extend_from_slice(&self.chunk[..n]),
                Err(e) if matches!(e.kind(), ErrorKind::WouldBlock | ErrorKind::TimedOut | ErrorKind::Interrupted) => {
                    if self.stop.load(Ordering::SeqCst) {
                        return Err(SourceError::Retry("the source is ending".to_string()));
                    }
                    if deadline.is_some_and(|d| Instant::now() >= d) {
                        return Ok(None);
                    }
                }
                Err(e) => return Err(lost("receive", e)),
            }
        }
    }

    fn message(&mut self, deadline: Option<Instant>) -> Result<Option<Message>, SourceError> {
        match self.frame(deadline)? {
            Some(Frame::Message(message)) => Ok(Some(message)),
            Some(Frame::CopyBoth) => Err(SourceError::Retry("the server began a stream nobody asked for".to_string())),
            None => Ok(None),
        }
    }

    /// Runs a statement and hands over its rows as they arrive. `what` names it in errors.
    /// After an error from `on_row` the connection must not be used again.
    pub fn each(&mut self, what: &str, sql: &str, on_row: &mut dyn FnMut(TextRow) -> Result<(), SourceError>) -> Result<(), SourceError> {
        let mut out = BytesMut::new();
        frontend::query(sql, &mut out).map_err(|e| SourceError::Stop(format!("{what}: {e}")))?;
        self.send(&out)?;
        let mut failed = None;
        loop {
            match self.message(None)? {
                Some(Message::DataRow(body)) => {
                    let damaged = |e: String| SourceError::Stop(format!("{what}: the answer cannot be read: {e}"));
                    let ranges: Vec<_> = body.ranges().collect().map_err(|e| damaged(e.to_string()))?;
                    let text = |range| std::str::from_utf8(&body.buffer()[range]).map_err(|e| damaged(e.to_string()));
                    on_row(ranges.into_iter().map(|r| r.map(text).transpose()).collect::<Result<_, _>>()?)?;
                }
                Some(Message::ErrorResponse(body)) => failed = Some(server_error(what, &body)),
                Some(Message::ReadyForQuery(_)) => return failed.map_or(Ok(()), Err),
                _ => {}
            }
        }
    }

    pub fn rows(&mut self, what: &str, sql: &str) -> Result<Vec<Vec<Option<String>>>, SourceError> {
        let mut rows = Vec::new();
        self.each(what, sql, &mut |row| {
            rows.push(row.into_iter().map(|v| v.map(str::to_string)).collect());
            Ok(())
        })?;
        Ok(rows)
    }

    pub fn run(&mut self, what: &str, sql: &str) -> Result<(), SourceError> {
        self.each(what, sql, &mut |_| Ok(()))
    }

    /// The first value of the first row.
    pub fn value(&mut self, what: &str, sql: &str) -> Result<String, SourceError> {
        let first = self.rows(what, sql)?.into_iter().next().and_then(|row| row.into_iter().next().flatten());
        first.ok_or_else(|| SourceError::Retry(format!("{what}: the server gave no answer")))
    }

    /// Runs START_REPLICATION. From then on only `copy_data` and `send_copy_data` may be used.
    pub fn start_copy(&mut self, sql: &str) -> Result<(), SourceError> {
        let mut out = BytesMut::new();
        frontend::query(sql, &mut out).map_err(|e| SourceError::Stop(format!("read the log: {e}")))?;
        self.send(&out)?;
        loop {
            match self.frame(None)? {
                Some(Frame::CopyBoth) => return Ok(()),
                Some(Frame::Message(Message::ErrorResponse(body))) => return Err(server_error("read the log", &body)),
                Some(Frame::Message(Message::ReadyForQuery(_))) => return Err(SourceError::Retry("the server did not begin the log stream".to_string())),
                _ => {}
            }
        }
    }

    /// The next piece of the stream, or None when nothing came for `wait`.
    pub fn copy_data(&mut self, wait: Duration) -> Result<Option<Bytes>, SourceError> {
        let deadline = Some(Instant::now() + wait);
        loop {
            match self.message(deadline)? {
                None => return Ok(None),
                Some(Message::CopyData(body)) => return Ok(Some(body.into_bytes())),
                Some(Message::ErrorResponse(body)) => return Err(server_error("read the log", &body)),
                Some(Message::CopyDone | Message::CommandComplete(_) | Message::ReadyForQuery(_)) => {
                    return Err(SourceError::Retry("the server ended the log stream".to_string()));
                }
                Some(_) => {}
            }
        }
    }

    pub fn send_copy_data(&mut self, data: &[u8]) -> Result<(), SourceError> {
        let mut out = BytesMut::new();
        frontend::CopyData::new(data).map_err(|e| lost("send", e))?.write(&mut out);
        self.send(&out)
    }
}

impl Drop for Client {
    fn drop(&mut self) {
        let mut out = BytesMut::new();
        frontend::terminate(&mut out);
        let _ = self.socket.write(&out);
    }
}

fn lost(what: &str, e: std::io::Error) -> SourceError {
    SourceError::Retry(format!("{what}: {e}"))
}

/// An error the server reported, and whether it can go away by itself.
fn server_error(what: &str, body: &ErrorResponseBody) -> SourceError {
    let (mut code, mut message) = (String::new(), String::new());
    let mut fields = body.fields();
    while let Ok(Some(field)) = fields.next() {
        let text = || String::from_utf8_lossy(field.value_bytes()).into_owned();
        match field.type_() {
            b'C' => code = text(),
            b'M' => message = text(),
            _ => {}
        }
    }
    let error = format!("{what}: {message} ({code})");
    // 55006: the slot is still in use by the connection before. 58P01: log files are gone.
    // Classes: 08 connection, 40 conflict with others, 53 out of resources, 57 shutdown, 58 system, XX internal.
    let passes = code == "55006" || (code != "58P01" && ["08", "40", "53", "57", "58", "XX"].iter().any(|class| code.starts_with(class)));
    if passes { SourceError::Retry(error) } else { SourceError::Stop(error) }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_a_near_server_gets_little_room() {
        let server = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let room = |answered| {
            let (tcp, _) = dial(&[server.local_addr().unwrap()]).unwrap();
            little_room(&tcp, answered).unwrap();
            SockRef::from(&tcp).recv_buffer_size().unwrap()
        };
        let (near, far) = (room(Duration::from_micros(300)), room(Duration::from_millis(40)));
        assert!(near <= 2 * NEAR_BUFFER, "near: {near}");
        assert!(far > near, "far: {far}, near: {near}");
    }
}
