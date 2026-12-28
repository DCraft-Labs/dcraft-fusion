// Connections to a MySQL or MariaDB server, and what the reader has to know about it.
use super::mariadb::Gtids;
use crate::message::Pos;
use crate::position::SourceError;
use crate::sources::SourceAssignment;
use crate::tls::{PemFiles, TlsMode, TlsSettings};
use ::mysql::prelude::Queryable;
use ::mysql::{ClientIdentity, Conn, DriverError, Error, Opts, OptsBuilder, SslOpts};
use std::collections::HashMap;
use std::time::Duration;

/// Errors a retry does not cure: wrong user or password, missing rights, lost log files.
const NEEDS_A_PERSON: [u16; 9] = [1044, 1045, 1142, 1143, 1227, 1236, 1373, 1698, 3118];
/// The server cannot send the log from the position it was asked for.
const LOG_REFUSED: u16 = 1236;

pub fn source_error(what: &str, e: Error) -> SourceError {
    let text = format!("{what}: {e}");
    match e {
        // The other reason for this error is a second reader with the same id.
        Error::MySqlError(m) if m.code == LOG_REFUSED && !m.message.contains("same server") => SourceError::Unreadable(text),
        Error::MySqlError(m) if NEEDS_A_PERSON.contains(&m.code) => SourceError::Stop(text),
        _ => SourceError::Retry(text),
    }
}

/// A position before the start of every file: read on after `gtids`, wherever that is.
pub const BY_GTID: u64 = 0;

/// A place in the binary log.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LogPos {
    pub file: String,
    pub pos: u64,
    /// MariaDB: the same place in words another server understands. None when it is not known.
    pub gtids: Option<Gtids>,
}

impl LogPos {
    pub fn parse(saved: &str) -> Option<Self> {
        let (place, gtids) = match saved.rsplit_once(';') {
            Some((place, gtids)) => (place, Some(Gtids::parse(gtids)?)),
            None => (saved, None),
        };
        let (file, pos) = place.rsplit_once(':')?;
        Some(Self { file: file.to_string(), pos: pos.parse().ok()?, gtids }).filter(|p| !p.file.is_empty())
    }

    /// The number in the file name: 123 for mysql-bin.000123.
    pub fn file_number(&self) -> Result<u64, SourceError> {
        self.file
            .rsplit_once('.')
            .and_then(|(_, n)| n.parse().ok())
            .ok_or_else(|| SourceError::Stop(format!("the binary log file '{}' has no number in its name", self.file)))
    }

    /// Below every event that ends after this place.
    pub fn as_pos(&self) -> Result<Pos, SourceError> {
        Ok([self.file_number()?, self.pos, 0])
    }
}

impl std::fmt::Display for LogPos {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}:{}", self.file, self.pos)?;
        self.gtids.as_ref().map_or(Ok(()), |g| write!(f, ";{g}"))
    }
}

pub struct Server {
    opts: OptsBuilder,
    /// The source itself, or None with an SSH tunnel.
    direct: Option<(String, u16)>,
    tls: TlsMode,
    _files: PemFiles,
}

impl Server {
    pub fn new(source: &SourceAssignment) -> Result<Self, SourceError> {
        let tls = TlsSettings::new(source)?;
        let mut files = PemFiles::default();
        let (host, port) = source.address();
        let mut opts = OptsBuilder::new()
            .ip_or_hostname(Some(host))
            .tcp_port(port)
            .user(Some(source.username.as_str()))
            .pass(Some(source.password.as_str()))
            .prefer_socket(false)
            .tcp_connect_timeout(Some(Duration::from_secs(15)))
            .tcp_keepalive_time_ms(Some(30_000))
            // Timestamps are read and written in UTC, text in UTF-8.
            .init(vec!["SET NAMES utf8mb4", "SET SESSION time_zone='+00:00'", "SET SESSION net_write_timeout=3600"]);
        if tls.mode != TlsMode::Disable {
            let mut ssl = SslOpts::default()
                .with_danger_accept_invalid_certs(matches!(tls.mode, TlsMode::Prefer | TlsMode::Require))
                .with_danger_skip_domain_validation(tls.mode != TlsMode::VerifyFull);
            if let Some(ca) = &tls.ca {
                ssl = ssl.with_root_cert_path(Some(files.path(ca)?));
            }
            if let (Some(cert), Some(key)) = (&tls.cert, &tls.key) {
                ssl = ssl.with_client_identity(Some(ClientIdentity::new(files.path(cert)?, files.path(key)?)));
            }
            opts = opts.ssl_opts(ssl);
        }
        let direct = source.tunnel.is_none().then(|| (source.host.clone(), source.port));
        Ok(Self { opts, direct, tls: tls.mode, _files: files })
    }

    /// A connection for queries. Those may take long, so it only has a generous time limit.
    pub fn connect(&self) -> Result<Conn, SourceError> {
        self.open(Duration::from_secs(3600))
    }

    /// A connection for the log. The server sends a sign of life twice a second (see
    /// `HEARTBEAT`), so silence means that the connection is gone.
    /// With `after`, MariaDB finds the place itself and sends what follows these transactions.
    pub fn connect_for_log(&self, after: Option<&Gtids>) -> Result<Conn, SourceError> {
        const HEARTBEAT: &str = "SET @master_heartbeat_period=500000000, @source_heartbeat_period=500000000";
        // 4: this reader knows global transaction ids. MySQL only stores the variable.
        const CAPABILITY: &str = "SET @mariadb_slave_capability=4";
        let mut conn = self.open(Duration::from_secs(60))?;
        conn.query_drop(HEARTBEAT).and_then(|()| conn.query_drop(CAPABILITY)).map_err(|e| source_error("set up the log connection", e))?;
        if let Some(gtids) = after {
            conn.exec_drop("SET @slave_connect_state=?, @slave_gtid_strict_mode=1", (gtids.to_string(),))
                .map_err(|e| source_error("name the transactions to continue after", e))?;
        }
        Ok(conn)
    }

    fn open(&self, read_timeout: Duration) -> Result<Conn, SourceError> {
        let opts = self.opts.clone().read_timeout(Some(read_timeout)).write_timeout(Some(Duration::from_secs(60)));
        let mut ways = vec![opts.clone()];
        if let Some((host, port)) = &self.direct {
            let checked = crate::netguard::resolve(host, *port)?;
            // The driver compares the certificate with the host it was given. Such a server has proved who it is.
            if self.tls != TlsMode::VerifyFull {
                ways = checked.iter().map(|a| opts.clone().ip_or_hostname(Some(a.ip().to_string()))).collect();
            }
        }
        let mut last = None;
        for way in ways {
            match self.open_one(way) {
                Err(e @ Error::IoError(_)) => last = Some(e), // the next address may answer
                r => return r.map_err(|e| source_error("connect", e)),
            }
        }
        Err(last.map_or_else(|| SourceError::Retry("connect: no address".to_string()), |e| source_error("connect", e)))
    }

    fn open_one(&self, opts: OptsBuilder) -> Result<Conn, Error> {
        match Conn::new(Opts::from(opts.clone())) {
            Err(Error::DriverError(DriverError::TlsNotSupported)) if self.tls == TlsMode::Prefer => Conn::new(Opts::from(opts.ssl_opts(None::<SslOpts>))),
            r => r,
        }
    }
}

pub struct ServerFacts {
    pub identity: String,
    /// The log names the columns of its rows.
    pub names_columns: bool,
    pub mariadb: bool,
}

impl ServerFacts {
    /// Two servers of one MariaDB replication setup differ in the first part, `server_id`.
    pub fn may_replace(&self, known: &str) -> bool {
        let number = |identity: &str| identity.split('/').next().map(str::to_string);
        self.mariadb && number(&self.identity) != number(known)
    }
}

/// Checks that the server writes a log that holds complete rows.
pub fn check_server(conn: &mut Conn) -> Result<ServerFacts, SourceError> {
    let rows: Vec<(String, String)> = conn
        .query(
            "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('log_bin','binlog_format','binlog_row_image','binlog_row_value_options',\
             'binlog_row_metadata','server_uuid','server_uid','server_id','gtid_domain_id','binlog_storage_engine')",
        )
        .map_err(|e| source_error("read the server's settings", e))?;
    let vars: HashMap<String, String> = rows.into_iter().map(|(k, v)| (k.to_lowercase(), v)).collect();
    let is = |name: &str, want: &str| vars.get(name).is_none_or(|v| v.eq_ignore_ascii_case(want));
    for (name, want) in [("log_bin", "ON"), ("binlog_format", "ROW"), ("binlog_row_image", "FULL"), ("binlog_row_value_options", "")] {
        if !is(name, want) {
            let has = vars.get(name).map_or("", String::as_str);
            return Err(SourceError::Stop(format!("the server has {name}='{has}', but complete rows need {name}='{want}'")));
        }
    }
    // Only MariaDB has this setting.
    let mariadb = vars.contains_key("gtid_domain_id");
    if let Some(engine) = vars.get("binlog_storage_engine").filter(|e| mariadb && !e.is_empty()) {
        return Err(SourceError::Stop(format!(
            "the server keeps its log inside the {engine} storage engine (binlog_storage_engine), which this reader does not support yet. It needs log files"
        )));
    }
    let names_columns = vars.get("binlog_row_metadata").is_some_and(|v| v.eq_ignore_ascii_case("FULL"));
    if !names_columns {
        log::warn!("the server's log does not name its columns (binlog_row_metadata is not FULL), so column names come from the current tables. Set it to FULL to be safe against tables that change while the reader is behind");
    }
    let name = ["server_uuid", "server_uid", "server_id"].iter().find_map(|k| vars.get(*k).filter(|v| !v.is_empty()));
    let mut identity = name.cloned().ok_or_else(|| SourceError::Stop("the server has no identity (server_uuid)".to_string()))?;
    if mariadb {
        let part = |name: &str| vars.get(name).map_or("", String::as_str);
        identity = format!("{}/{}", part("server_id"), part("server_uid"));
    }
    Ok(ServerFacts { identity, names_columns, mariadb })
}

/// The end of the server's log.
pub fn current_position(conn: &mut Conn) -> Result<LogPos, SourceError> {
    // Renamed in MySQL 8.2 and gone under the old name in 8.4. MariaDB knows the old one.
    let row: Option<::mysql::Row> = match conn.query_first("SHOW BINARY LOG STATUS") {
        Ok(r) => r,
        Err(Error::MySqlError(e)) if e.code == 1064 => conn.query_first("SHOW MASTER STATUS").map_err(|e| source_error("read the log position", e))?,
        Err(e) => return Err(source_error("read the log position", e)),
    };
    let row = row.ok_or_else(|| SourceError::Stop("the server reports no log position: is its binary log on?".to_string()))?;
    match (row.get::<String, _>(0), row.get::<u64, _>(1)) {
        (Some(file), Some(pos)) => Ok(LogPos { file, pos, gtids: None }),
        _ => Err(SourceError::Stop("the server's log position cannot be read".to_string())),
    }
}

/// Fails when the server has deleted this part of its log, or never had it.
pub fn check_log_holds(conn: &mut Conn, at: &LogPos) -> Result<(), SourceError> {
    let files: Vec<::mysql::Row> = conn.query("SHOW BINARY LOGS").map_err(|e| source_error("list the log files", e))?;
    let size = files.iter().find(|f| f.get::<String, _>(0).as_ref() == Some(&at.file)).and_then(|f| f.get::<u64, _>(1));
    if size.is_none_or(|size| size < at.pos) {
        return Err(SourceError::Unreadable(format!("the server no longer has the log at {at}")));
    }
    Ok(())
}

/// MariaDB: the last transaction of every server and domain in the log.
pub fn gtids_in_log(conn: &mut Conn) -> Result<Gtids, SourceError> {
    let text: Option<String> = conn.query_first("SELECT @@GLOBAL.gtid_binlog_state").map_err(|e| source_error("read the global transaction ids", e))?;
    let text = text.unwrap_or_default();
    Gtids::parse(&text).ok_or_else(|| SourceError::Stop(format!("the global transaction ids '{text}' cannot be read")))
}

/// MariaDB: the last transactions before a place in the log.
pub fn gtids_at(conn: &mut Conn, at: &LogPos) -> Result<Gtids, SourceError> {
    let text: Option<Option<String>> =
        conn.exec_first("SELECT BINLOG_GTID_POS(?, ?)", (&at.file, at.pos)).map_err(|e| source_error("read the global transaction ids", e))?;
    let text = text.flatten().ok_or_else(|| SourceError::Unreadable(format!("the server no longer has the log at {at}. Reload this source")))?;
    Gtids::parse(&text).ok_or_else(|| SourceError::Stop(format!("the global transaction ids '{text}' cannot be read")))
}

/// Character set names by collation id. The log names character sets by these ids.
pub fn charsets(conn: &mut Conn) -> Result<HashMap<u16, String>, SourceError> {
    // Since 10.10, MariaDB lists collations that serve several character sets only here.
    let shared = "SELECT ID, CHARACTER_SET_NAME FROM INFORMATION_SCHEMA.COLLATION_CHARACTER_SET_APPLICABILITY WHERE ID IS NOT NULL";
    let all = "SELECT ID, CHARACTER_SET_NAME FROM INFORMATION_SCHEMA.COLLATIONS WHERE ID IS NOT NULL AND CHARACTER_SET_NAME IS NOT NULL";
    let rows: Vec<(u64, String)> = match conn.query(shared) {
        Err(Error::MySqlError(e)) if e.code == 1054 => conn.query(all), // no such column
        r => r,
    }
    .map_err(|e| source_error("read the collations", e))?;
    Ok(rows.into_iter().filter_map(|(id, name)| Some((u16::try_from(id).ok()?, name))).collect())
}
