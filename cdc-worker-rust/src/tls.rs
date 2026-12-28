// TLS settings of a source, as the control plane stores them: `ssl_mode`, `ssl_ca`, `ssl_cert`
// and `ssl_key`. Certificates are PEM text. A path is refused: whoever may edit a source could make
// the worker open any of its files.
use crate::position::SourceError;
use crate::sources::SourceAssignment;
use rustls::client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier};
use rustls::client::WebPkiServerVerifier;
use rustls::crypto::{verify_tls12_signature, verify_tls13_signature, CryptoProvider};
use rustls::pki_types::{CertificateDer, ServerName, UnixTime};
use rustls::{CertificateError, ClientConfig, DigitallySignedStruct, RootCertStore, SignatureScheme};
use std::io::Write;
use std::os::unix::fs::OpenOptionsExt;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TlsMode {
    Disable,
    /// TLS if the server has it, else plain. Protects against nothing but listening in.
    Prefer,
    /// TLS, whoever answers
    Require,
    /// TLS, with a certificate of a known authority
    VerifyCa,
    /// the same, and the certificate must name the host
    VerifyFull,
}

#[derive(Clone)]
pub struct TlsSettings {
    pub mode: TlsMode,
    pub ca: Option<String>,
    pub cert: Option<String>,
    pub key: Option<String>,
}

impl TlsSettings {
    pub fn new(source: &SourceAssignment) -> Result<Self, SourceError> {
        let text = |key: &str| {
            let value = source.ssl_config.as_ref()?.get(key)?.as_str()?.trim();
            (!value.is_empty()).then(|| value.to_string())
        };
        let mode = match text("ssl_mode").map(|m| m.to_lowercase().replace('_', "-")).as_deref() {
            _ if source.ssl_enabled != Some(true) => TlsMode::Disable,
            None | Some("require") | Some("required") => TlsMode::Require,
            Some("disable") | Some("disabled") => TlsMode::Disable,
            Some("allow") | Some("prefer") | Some("preferred") => TlsMode::Prefer,
            Some("verify-ca") => TlsMode::VerifyCa,
            Some("verify-full") | Some("verify-identity") => TlsMode::VerifyFull,
            Some(other) => return Err(SourceError::Stop(format!("ssl_mode '{other}' is not known"))),
        };
        let settings = Self { mode, ca: text("ssl_ca"), cert: text("ssl_cert"), key: text("ssl_key") };
        if mode != TlsMode::Disable {
            for (name, value) in [("ssl_ca", &settings.ca), ("ssl_cert", &settings.cert), ("ssl_key", &settings.key)] {
                if value.as_deref().is_some_and(|v| !is_pem(v)) {
                    return Err(SourceError::Stop(format!("{name} must be the text of the certificate or key, with its BEGIN line. The path of a file is not accepted")));
                }
            }
        }
        if settings.cert.is_some() != settings.key.is_some() {
            return Err(SourceError::Stop("a client certificate needs both ssl_cert and ssl_key".to_string()));
        }
        Ok(settings)
    }
}

impl TlsSettings {
    /// The settings for connections this worker encrypts itself.
    pub fn client_config(&self) -> Result<ClientConfig, SourceError> {
        let bad = |what: &str, e: &dyn std::fmt::Display| SourceError::Stop(format!("{what} cannot be used: {e}"));
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let chain = if matches!(self.mode, TlsMode::VerifyCa | TlsMode::VerifyFull) {
            let mut roots = RootCertStore::empty();
            match &self.ca {
                Some(ca) => {
                    for cert in rustls_pemfile::certs(&mut ca.as_bytes()) {
                        roots.add(cert.map_err(|e| bad("ssl_ca", &e))?).map_err(|e| bad("ssl_ca", &e))?;
                    }
                }
                None => roots.extend(webpki_roots::TLS_SERVER_ROOTS.iter().cloned()),
            }
            Some(WebPkiServerVerifier::builder_with_provider(Arc::new(roots), provider.clone()).build().map_err(|e| bad("ssl_ca", &e))?)
        } else {
            None
        };
        let builder = ClientConfig::builder_with_provider(provider.clone()).with_safe_default_protocol_versions().map_err(|e| bad("TLS", &e))?;
        let verifier = Arc::new(Verifier { chain, names: self.mode == TlsMode::VerifyFull, provider });
        let builder = builder.dangerous().with_custom_certificate_verifier(verifier);
        let (Some(cert), Some(key)) = (&self.cert, &self.key) else {
            return Ok(builder.with_no_client_auth());
        };
        let certs = rustls_pemfile::certs(&mut cert.as_bytes()).collect::<Result<Vec<_>, _>>().map_err(|e| bad("ssl_cert", &e))?;
        let key = rustls_pemfile::private_key(&mut key.as_bytes()).map_err(|e| bad("ssl_key", &e))?;
        let key = key.ok_or_else(|| bad("ssl_key", &"it holds no private key"))?;
        builder.with_client_auth_cert(certs, key).map_err(|e| bad("ssl_cert", &e))
    }
}

/// Checks as much of the server's certificate as the mode asks for.
#[derive(Debug)]
struct Verifier {
    /// None: any certificate will do
    chain: Option<Arc<WebPkiServerVerifier>>,
    /// whether the certificate must name the host
    names: bool,
    provider: Arc<CryptoProvider>,
}

impl ServerCertVerifier for Verifier {
    fn verify_server_cert(
        &self,
        cert: &CertificateDer<'_>,
        intermediates: &[CertificateDer<'_>],
        name: &ServerName<'_>,
        ocsp: &[u8],
        now: UnixTime,
    ) -> Result<ServerCertVerified, rustls::Error> {
        let Some(chain) = &self.chain else {
            return Ok(ServerCertVerified::assertion());
        };
        match chain.verify_server_cert(cert, intermediates, name, ocsp, now) {
            // The name is checked last, so the certificate is good apart from it.
            Err(rustls::Error::InvalidCertificate(CertificateError::NotValidForName | CertificateError::NotValidForNameContext { .. })) if !self.names => {
                Ok(ServerCertVerified::assertion())
            }
            r => r,
        }
    }

    fn verify_tls12_signature(&self, message: &[u8], cert: &CertificateDer<'_>, dss: &DigitallySignedStruct) -> Result<HandshakeSignatureValid, rustls::Error> {
        verify_tls12_signature(message, cert, dss, &self.provider.signature_verification_algorithms)
    }

    fn verify_tls13_signature(&self, message: &[u8], cert: &CertificateDer<'_>, dss: &DigitallySignedStruct) -> Result<HandshakeSignatureValid, rustls::Error> {
        verify_tls13_signature(message, cert, dss, &self.provider.signature_verification_algorithms)
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        self.provider.signature_verification_algorithms.supported_schemes()
    }
}

fn is_pem(setting: &str) -> bool {
    setting.contains("-----BEGIN")
}

fn file_name() -> String {
    static NEXT: AtomicU64 = AtomicU64::new(0);
    format!("cdc-tls-{}-{}.pem", std::process::id(), NEXT.fetch_add(1, Ordering::Relaxed))
}

/// PEM text written to private files, for libraries that only take paths. Removed when dropped.
#[derive(Default)]
pub struct PemFiles {
    written: Vec<PathBuf>,
}

impl PemFiles {
    pub fn path(&mut self, setting: &str) -> Result<PathBuf, SourceError> {
        self.write(&file_name(), setting.as_bytes())
    }

    /// One file with several settings, for libraries that want a certificate and its key together.
    pub fn joined(&mut self, settings: &[&str]) -> Result<PathBuf, SourceError> {
        let mut all = Vec::new();
        for setting in settings {
            all.extend(setting.as_bytes());
            all.push(b'\n');
        }
        self.write(&file_name(), &all)
    }

    fn write(&mut self, name: &str, bytes: &[u8]) -> Result<PathBuf, SourceError> {
        let path = std::env::temp_dir().join(name);
        let written = std::fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(&path).and_then(|mut f| f.write_all(bytes));
        self.written.push(path.clone());
        written.map_err(|e| SourceError::Retry(format!("a TLS certificate cannot be written to a temporary file: {e}")))?;
        Ok(path)
    }
}

impl Drop for PemFiles {
    fn drop(&mut self) {
        for path in &self.written {
            let _ = std::fs::remove_file(path);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn settings(field: &str, value: &str) -> Result<TlsSettings, SourceError> {
        let mut all = json!({"ssl_mode": "verify-ca", "ssl_cert": "-----BEGIN CERTIFICATE-----", "ssl_key": "-----BEGIN PRIVATE KEY-----"});
        all[field] = json!(value);
        let source = json!({"source_id": "s", "connector_type": "mysql", "host": "a", "port": 1, "database_name": "d", "username": "u", "password": "p", "bank_id": "", "tenant_id": "",
            "ssl_enabled": true, "ssl_config": all});
        TlsSettings::new(&serde_json::from_value(source).unwrap())
    }

    #[test]
    fn a_path_is_refused() {
        let file = std::env::temp_dir().join(format!("tls-canary-{}", std::process::id()));
        std::fs::write(&file, "canary").unwrap();
        for field in ["ssl_ca", "ssl_cert", "ssl_key"] {
            // The answer is the same for a file that is there and one that is not.
            let told: Vec<String> = [file.to_str().unwrap(), "/does/not/exist"]
                .iter()
                .map(|path| match settings(field, path) {
                    Err(SourceError::Stop(why)) => why,
                    _ => panic!("{field} accepts a path"),
                })
                .collect();
            assert!(told[0] == told[1] && told[0].contains(field) && !told[0].contains("canary"));
        }
        std::fs::remove_file(file).unwrap();
        assert!(settings("ssl_ca", "-----BEGIN CERTIFICATE-----").is_ok());
    }
}
