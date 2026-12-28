// How a MongoDB source is reached: its members, the options of the connection, TLS and the SSH tunnel.
use crate::position::SourceError;
use crate::sources::SourceAssignment;
use crate::tls::{PemFiles, TlsMode, TlsSettings};
use crate::tunnel::Tunnel;
use mongodb::options::{ClientOptions, ReadPreference, SelectionCriteria, Tls, TlsOptions};
use mongodb::sync::Client;
use serde::Deserialize;
use std::sync::Arc;

/// As the control plane stores and checks them (services/platform/mongo_options.py).
#[derive(Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct MongoOptions {
    pub auth_source: String,
    pub replica_set: String,
    /// more members, as host:port with commas between them
    pub extra_hosts: String,
    pub read_preference: String,
    /// more options as in a connection string: a=1&b=2
    pub uri_params: String,
}

pub struct MongoLogin {
    options: ClientOptions,
    _files: PemFiles,
    _tunnel: Option<Arc<Tunnel>>,
}

impl MongoLogin {
    pub fn new(source: &SourceAssignment) -> Result<Arc<Self>, SourceError> {
        let mut options = ClientOptions::parse(uri(source)).run().map_err(|e| SourceError::Stop(format!("the MongoDB options of this source cannot be used: {e}")))?;
        let mut files = PemFiles::default();
        if let Some(tls) = tls(&TlsSettings::new(source)?, &mut files)? {
            options.tls = Some(Tls::Enabled(tls));
        }
        Ok(Arc::new(Self { options, _files: files, _tunnel: source.tunnel.clone() }))
    }

    pub fn client(&self) -> Result<Client, mongodb::error::Error> {
        Client::with_options(self.options.clone())
    }

    /// Whether documents may come from a member that is behind the primary.
    pub fn reads_secondaries(&self) -> bool {
        !matches!(self.options.selection_criteria, None | Some(SelectionCriteria::ReadPreference(ReadPreference::Primary)))
    }
}

fn uri(source: &SourceAssignment) -> String {
    let o = &source.mongo;
    let (host, port) = source.address();
    let login = if source.username.is_empty() { String::new() } else { format!("{}:{}@", encoded(&source.username), encoded(&source.password)) };
    let mut hosts = format!("{host}:{port}");
    let mut params = Vec::new();
    if source.tunnel.is_some() {
        // The other members are not behind this port.
        params.push("directConnection=true".to_string());
    } else if !o.extra_hosts.is_empty() {
        hosts = format!("{hosts},{}", o.extra_hosts);
    }
    if !login.is_empty() {
        params.push(format!("authSource={}", encoded(if o.auth_source.is_empty() { "admin" } else { &o.auth_source })));
    }
    if !o.replica_set.is_empty() {
        params.push(format!("replicaSet={}", encoded(&o.replica_set)));
    }
    if !o.read_preference.is_empty() {
        params.push(format!("readPreference={}", encoded(&o.read_preference)));
    }
    if !o.uri_params.is_empty() {
        params.push(o.uri_params.clone());
    }
    format!("mongodb://{login}{hosts}/{}?{}", encoded(&source.database_name), params.join("&"))
}

fn encoded(s: &str) -> String {
    let plain = |b: u8| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~');
    s.bytes().map(|b| if plain(b) { (b as char).to_string() } else { format!("%{b:02X}") }).collect()
}

/// The driver checks the name of the host whenever it checks the certificate, so `verify-ca` is
/// as strict as `verify-full`. It has no "TLS if possible", which becomes "TLS".
fn tls(settings: &TlsSettings, files: &mut PemFiles) -> Result<Option<TlsOptions>, SourceError> {
    if settings.mode == TlsMode::Disable {
        return Ok(None);
    }
    let mut out = TlsOptions::default();
    out.allow_invalid_certificates = Some(!matches!(settings.mode, TlsMode::VerifyCa | TlsMode::VerifyFull));
    if let Some(ca) = &settings.ca {
        out.ca_file_path = Some(files.path(ca)?);
    }
    if let (Some(cert), Some(key)) = (&settings.cert, &settings.key) {
        out.cert_key_file_path = Some(files.joined(&[cert, key])?);
    }
    Ok(Some(out))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn source(mongo: serde_json::Value) -> SourceAssignment {
        serde_json::from_value(json!({
            "source_id": "s", "connector_type": "mongodb", "host": "a", "port": 27017, "database_name": "shop", "username": "u@x", "password": "p:/", "bank_id": "", "tenant_id": "",
            "mongo": mongo,
        }))
        .unwrap()
    }

    #[test]
    fn every_option_reaches_the_driver() {
        let given = json!({"auth_source": "users", "replica_set": "rs0", "extra_hosts": "b:27018,c", "read_preference": "secondaryPreferred", "uri_params": "maxStalenessSeconds=120&appName=copy"});
        let login = MongoLogin::new(&source(given)).ok().unwrap();
        let o = &login.options;
        assert_eq!(o.hosts.iter().map(ToString::to_string).collect::<Vec<_>>(), ["a:27017", "b:27018", "c:27017"]);
        assert_eq!((o.repl_set_name.as_deref(), o.app_name.as_deref()), (Some("rs0"), Some("copy")));
        let credential = o.credential.as_ref().unwrap();
        assert_eq!((credential.source.as_deref(), credential.username.as_deref(), credential.password.as_deref()), (Some("users"), Some("u@x"), Some("p:/")));
        assert!(login.reads_secondaries());
    }

    #[test]
    fn without_options_it_reads_the_primary() {
        let login = MongoLogin::new(&source(json!({}))).ok().unwrap();
        assert_eq!(login.options.credential.as_ref().unwrap().source.as_deref(), Some("admin"));
        assert!(!login.reads_secondaries() && login.options.tls.is_none());
    }

    #[test]
    fn an_option_the_driver_does_not_know_stops_the_source() {
        assert!(matches!(MongoLogin::new(&source(json!({"uri_params": "nonsense=1"}))), Err(SourceError::Stop(_))));
    }

    #[test]
    fn tls_settings_are_used() {
        let mut s = source(json!({}));
        (s.ssl_enabled, s.ssl_config) = (Some(true), Some(json!({"ssl_mode": "verify-ca", "ssl_ca": "-----BEGIN CERTIFICATE-----"})));
        let login = MongoLogin::new(&s).ok().unwrap();
        let Some(Tls::Enabled(tls)) = &login.options.tls else { panic!("TLS is off") };
        assert_eq!(tls.allow_invalid_certificates, Some(false));
        assert_eq!(std::fs::read_to_string(tls.ca_file_path.as_ref().unwrap()).unwrap(), "-----BEGIN CERTIFICATE-----");
    }
}
