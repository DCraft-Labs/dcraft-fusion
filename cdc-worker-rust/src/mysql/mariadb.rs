// What MariaDB does differently from MySQL: global transaction ids, compressed log entries and
// columns, and column types the log only shows as bytes. Layouts follow MariaDB's
// sql/log_event.cc, sql/field_comp.cc and plugin/type_uuid/sql_type_uuid.h.
use flate2::read::{DeflateDecoder, ZlibDecoder};
use mysql_common::binlog::consts::EventType;
use mysql_common::binlog::events::{BinlogEventHeader, Event};
use mysql_common::constants::ColumnType;
use mysql_common::proto::MySerialize;
use std::io::Read;

pub const GTID_ENTRY: u8 = 162;
const QUERY_COMPRESSED: u8 = 165;
const BLOB_COMPRESSED: u8 = 140;
const VARCHAR_COMPRESSED: u8 = 141;
/// table id and flags in front of a table description or of rows
const ROWS_HEADER: usize = 8;
/// thread, time, length of the schema name, error code, length of the status variables
const QUERY_HEADER: usize = 13;

/// A global transaction id: `domain-server-sequence`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Gtid {
    domain: u32,
    server: u32,
    sequence: u64,
}

/// The last transaction of every domain: a place in the log that every replica knows.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Gtids(Vec<Gtid>);

impl Gtids {
    pub fn parse(text: &str) -> Option<Self> {
        let one = |s: &str| {
            let mut parts = s.trim().split('-');
            let gtid = Gtid { domain: parts.next()?.parse().ok()?, server: parts.next()?.parse().ok()?, sequence: parts.next()?.parse().ok()? };
            parts.next().is_none().then_some(gtid)
        };
        let text = text.trim();
        if text.is_empty() { Some(Self::default()) } else { text.split(',').map(one).collect::<Option<_>>().map(Self) }
    }

    /// Whether a server with this in its log (`gtid_binlog_state`) has come as far as `self`.
    pub fn are_in(&self, log: &Gtids) -> bool {
        self.0.iter().all(|mine| log.0.iter().any(|g| g.domain == mine.domain && g.sequence >= mine.sequence))
    }

    pub fn add(&mut self, gtid: Gtid) {
        match self.0.iter_mut().find(|g| g.domain == gtid.domain) {
            Some(g) => *g = gtid,
            None => self.0.push(gtid),
        }
    }
}

impl std::fmt::Display for Gtids {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        for (i, g) in self.0.iter().enumerate() {
            write!(f, "{}{}-{}-{}", if i > 0 { "," } else { "" }, g.domain, g.server, g.sequence)?;
        }
        Ok(())
    }
}

/// The entry that begins a transaction.
pub struct TransactionStart {
    pub gtid: Gtid,
    /// It holds one statement, and no commit follows.
    pub standalone: bool,
    /// The XA transaction that is prepared here, named as in the later `XA COMMIT`.
    pub xa: Option<String>,
}

pub fn transaction_start(event: &Event) -> Option<TransactionStart> {
    const STANDALONE: u8 = 1;
    const GROUP_COMMIT_ID: u8 = 2;
    const PREPARED_XA: u8 = 64;
    let data = event.data();
    let sequence = u64::from_le_bytes(data.get(..8)?.try_into().ok()?);
    let domain = u32::from_le_bytes(data.get(8..12)?.try_into().ok()?);
    let flags = *data.get(12)?;
    let xa = if flags & PREPARED_XA != 0 {
        let at = if flags & GROUP_COMMIT_ID != 0 { 21 } else { 13 };
        let format = u32::from_le_bytes(data.get(at..at + 4)?.try_into().ok()?);
        let (global, branch) = (*data.get(at + 4)? as usize, *data.get(at + 5)? as usize);
        let id = data.get(at + 6..at + 6 + global + branch)?;
        Some(format!("x'{}',x'{}',{format}", hex::encode(&id[..global]), hex::encode(&id[global..])))
    } else {
        None
    };
    Some(TransactionStart { gtid: Gtid { domain, server: event.header().server_id(), sequence }, standalone: flags & STANDALONE != 0, xa })
}

/// An entry in the form MySQL writes it.
pub struct Translated {
    pub event: Event,
    /// table descriptions: the columns whose values are compressed one by one
    pub packed: Vec<usize>,
}

/// None for an entry that needs no translation.
pub fn translate(event: &Event) -> Result<Option<Translated>, String> {
    use EventType::*;
    let kind = event.header().event_type_raw();
    let data = event.data();
    let (kind, data, packed) = match kind {
        k if k == TABLE_MAP_EVENT as u8 => match plain_types(data)? {
            Some((data, packed)) => (TABLE_MAP_EVENT, data, packed),
            None => return Ok(None),
        },
        QUERY_COMPRESSED => {
            let head = data.get(..QUERY_HEADER).ok_or("it is too short")?;
            let (schema, variables) = (head[8] as usize, u16::from_le_bytes([head[11], head[12]]) as usize);
            (QUERY_EVENT, inflate_from(data, QUERY_HEADER + variables + schema + 1)?, Vec::new())
        }
        166 => (WRITE_ROWS_EVENT_V1, inflate_rows(data, false, 1)?, Vec::new()),
        167 => (UPDATE_ROWS_EVENT_V1, inflate_rows(data, false, 2)?, Vec::new()),
        168 => (DELETE_ROWS_EVENT_V1, inflate_rows(data, false, 1)?, Vec::new()),
        169 => (WRITE_ROWS_EVENT, inflate_rows(data, true, 1)?, Vec::new()),
        170 => (UPDATE_ROWS_EVENT, inflate_rows(data, true, 2)?, Vec::new()),
        171 => (DELETE_ROWS_EVENT, inflate_rows(data, true, 1)?, Vec::new()),
        _ => return Ok(None),
    };
    let event = rebuild(event, kind, &data).map_err(|e| e.to_string())?;
    Ok(Some(Translated { event, packed }))
}

fn rebuild(event: &Event, kind: EventType, data: &[u8]) -> std::io::Result<Event> {
    let old = event.header();
    let size = u32::try_from(BinlogEventHeader::LEN + data.len()).map_err(std::io::Error::other)?;
    let mut raw = Vec::with_capacity(size as usize);
    BinlogEventHeader::new(old.timestamp(), kind, old.server_id(), size, old.log_pos(), old.flags()).serialize(&mut raw);
    raw.extend_from_slice(data);
    // The checksum was compared before, and it does not belong to these bytes.
    let mut footer = event.footer();
    footer.set_checksum_enabled(false);
    Event::read(&event.fde().clone().with_footer(footer), &raw[..])
}

/// A table description with compressed column types replaced by the plain ones, which keep the
/// same details. None when there are none.
fn plain_types(data: &[u8]) -> Result<Option<(Vec<u8>, Vec<usize>)>, String> {
    let short = || "the description of a table is too short".to_string();
    let mut at = ROWS_HEADER;
    for _ in 0..2 {
        at += *data.get(at).ok_or_else(short)? as usize + 2; // a length, the name, a zero
    }
    let columns = length(data, &mut at).ok_or_else(short)?;
    let end = at.checked_add(columns).filter(|end| *end <= data.len()).ok_or_else(short)?;
    let packed: Vec<usize> = (0..columns).filter(|i| matches!(data[at + i], BLOB_COMPRESSED | VARCHAR_COMPRESSED)).collect();
    if packed.is_empty() {
        return Ok(None);
    }
    let mut data = data.to_vec();
    for kind in &mut data[at..end] {
        *kind = match *kind {
            BLOB_COMPRESSED => ColumnType::MYSQL_TYPE_BLOB as u8,
            VARCHAR_COMPRESSED => ColumnType::MYSQL_TYPE_VARCHAR as u8,
            other => other,
        };
    }
    Ok(Some((data, packed)))
}

/// A number in MySQL's length encoding.
fn length(data: &[u8], at: &mut usize) -> Option<usize> {
    let first = *data.get(*at)?;
    let bytes = match first {
        0..=250 => 0,
        252 => 2,
        253 => 3,
        254 => 8,
        _ => return None,
    };
    let start = *at + 1;
    *at = start + bytes;
    if bytes == 0 {
        return Some(first as usize);
    }
    data.get(start..*at)?.iter().rev().try_fold(0usize, |n, b| n.checked_mul(256)?.checked_add(*b as usize))
}

/// Only the rows are compressed, not the list of columns in front of them.
fn inflate_rows(data: &[u8], extra_header: bool, bitmaps: usize) -> Result<Vec<u8>, String> {
    let short = || "it is too short".to_string();
    let mut at = ROWS_HEADER;
    if extra_header {
        at += u16::from_le_bytes(data.get(at..at + 2).ok_or_else(short)?.try_into().map_err(|_| short())?) as usize;
    }
    let columns = length(data, &mut at).ok_or_else(short)?;
    inflate_from(data, at + bitmaps * columns.div_ceil(8))
}

/// Keeps `data` up to `at` and unpacks what follows: a byte with the method and the size of the
/// length, the length, and a zlib stream.
fn inflate_from(data: &[u8], at: usize) -> Result<Vec<u8>, String> {
    let packed = data.get(at..).filter(|p| !p.is_empty()).ok_or("it is too short")?;
    if packed[0] & 0xF8 != 0x80 {
        return Err(format!("its compression method {:#x} is not known", packed[0]));
    }
    let mut out = data[..at].to_vec();
    inflate(packed, false, &mut out)?;
    Ok(out)
}

fn inflate(packed: &[u8], raw: bool, out: &mut Vec<u8>) -> Result<(), String> {
    let digits = (packed[0] & 7) as usize;
    let len = packed.get(1..1 + digits).ok_or("a compressed value is too short")?.iter().fold(0u64, |n, b| n << 8 | *b as u64);
    let stream = &packed[1 + digits..];
    let before = out.len() as u64;
    // One byte more than promised, to notice a wrong length without unpacking all of it
    let read = if raw { DeflateDecoder::new(stream).take(len + 1).read_to_end(out) } else { ZlibDecoder::new(stream).take(len + 1).read_to_end(out) };
    read.map_err(|e| format!("damaged compressed data: {e}"))?;
    if out.len() as u64 - before != len {
        return Err("damaged compressed data: its length is wrong".to_string());
    }
    Ok(())
}

/// The value of a COMPRESSED column.
pub fn unpack(value: &[u8]) -> Result<Vec<u8>, String> {
    match value.first() {
        None => Ok(Vec::new()),
        Some(method) => match method >> 4 {
            0 => Ok(value[1..].to_vec()), // too short to be worth it
            8 => {
                let mut out = Vec::new();
                inflate(value, method & 8 != 0, &mut out)?;
                Ok(out)
            }
            other => Err(format!("the compression method {other} is not known")),
        },
    }
}

/// UUIDs of versions 1 to 5 are stored with their parts in reverse order, so that they sort by
/// time. The test for that is MariaDB's own (`rec_need_swap`).
pub fn uuid(stored: &[u8]) -> Result<String, String> {
    let b = exactly::<16>(stored)?;
    let mut id = b;
    if b[6] & b[8].wrapping_neg() & 0x80 != 0 {
        id[..4].copy_from_slice(&b[12..]);
        id[4..6].copy_from_slice(&b[10..12]);
        id[6..8].copy_from_slice(&b[8..10]);
        id[8..10].copy_from_slice(&b[6..8]);
        id[10..].copy_from_slice(&b[..6]);
    }
    let hex = hex::encode(id);
    Ok(format!("{}-{}-{}-{}-{}", &hex[..8], &hex[8..12], &hex[12..16], &hex[16..20], &hex[20..]))
}

pub fn inet4(stored: &[u8]) -> Result<String, String> {
    Ok(std::net::Ipv4Addr::from(exactly::<4>(stored)?).to_string())
}

pub fn inet6(stored: &[u8]) -> Result<String, String> {
    Ok(std::net::Ipv6Addr::from(exactly::<16>(stored)?).to_string())
}

/// The log leaves out zero bytes at the end.
fn exactly<const N: usize>(stored: &[u8]) -> Result<[u8; N], String> {
    let mut out = [0; N];
    out.get_mut(..stored.len()).ok_or_else(|| format!("a value of {N} bytes has {}", stored.len()))?.copy_from_slice(stored);
    Ok(out)
}
