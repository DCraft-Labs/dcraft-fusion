// Decodes the messages of pgoutput, protocol version 1.
// https://www.postgresql.org/docs/current/protocol-logicalrep-message-formats.html
use super::catalog::RawColumn;

/// Milliseconds from 1970 to 2000, where PostgreSQL begins to count.
const EPOCH_2000_MS: i64 = 946_684_800_000;

pub enum Field<'a> {
    Null,
    /// A large value that this update did not touch, so the log leaves it out
    Unchanged,
    Text(&'a str),
}

pub type Tuple<'a> = Vec<Field<'a>>;

pub enum LogMessage<'a> {
    Begin { commit: u64, ts: i64 },
    Commit { end: u64, ts: i64 },
    Relation { id: u32, schema: String, table: String, columns: Vec<RawColumn> },
    Insert { table: u32, new: Tuple<'a> },
    /// `old` is None unless the whole old row was logged.
    Update { table: u32, old: Option<Tuple<'a>>, new: Tuple<'a> },
    Delete { table: u32, old: Option<Tuple<'a>> },
    Truncate { tables: Vec<u32> },
    /// Origins, type names and messages of applications
    Other,
}

pub fn millis(micros_since_2000: i64) -> i64 {
    micros_since_2000.div_euclid(1000) + EPOCH_2000_MS
}

pub fn decode(data: &[u8]) -> Result<LogMessage<'_>, String> {
    let mut r = Reader(data);
    let message = match r.byte()? {
        b'B' => {
            let (commit, ts) = (r.u64()?, millis(r.u64()? as i64));
            r.u32()?; // transaction number
            LogMessage::Begin { commit, ts }
        }
        b'C' => {
            r.byte()?; // flags
            r.u64()?; // the commit position, already known from Begin
            LogMessage::Commit { end: r.u64()?, ts: millis(r.u64()? as i64) }
        }
        b'R' => {
            let (id, schema, table) = (r.u32()?, r.text()?.to_string(), r.text()?.to_string());
            r.byte()?; // replica identity
            let count = r.u16()?;
            let mut columns = Vec::with_capacity(count as usize);
            for _ in 0..count {
                r.byte()?; // part of the replica identity
                columns.push((r.text()?.to_string(), r.u32()?, r.u32()? as i32));
            }
            LogMessage::Relation { id, schema, table, columns }
        }
        b'I' => {
            let table = r.u32()?;
            r.expect(b'N')?;
            LogMessage::Insert { table, new: r.tuple()? }
        }
        b'U' => {
            let table = r.u32()?;
            let mut old = None;
            let mut kind = r.byte()?;
            if kind == b'O' || kind == b'K' {
                let tuple = r.tuple()?;
                old = (kind == b'O').then_some(tuple);
                kind = r.byte()?;
            }
            if kind != b'N' {
                return Err("an update holds no new row".to_string());
            }
            LogMessage::Update { table, old, new: r.tuple()? }
        }
        b'D' => {
            let table = r.u32()?;
            let whole = r.byte()? == b'O';
            let tuple = r.tuple()?;
            LogMessage::Delete { table, old: whole.then_some(tuple) }
        }
        b'T' => {
            let count = r.u32()?;
            r.byte()?; // options
            LogMessage::Truncate { tables: (0..count).map(|_| r.u32()).collect::<Result<_, _>>()? }
        }
        b'O' | b'Y' | b'M' => return Ok(LogMessage::Other),
        other => return Err(format!("its type '{}' is not known", other.escape_ascii())),
    };
    if r.0.is_empty() { Ok(message) } else { Err("it is longer than expected".to_string()) }
}

/// Reads fields from the front of a message.
pub struct Reader<'a>(pub &'a [u8]);

impl<'a> Reader<'a> {
    fn take(&mut self, n: usize) -> Result<&'a [u8], String> {
        let (head, rest) = self.0.split_at_checked(n).ok_or("it is shorter than expected")?;
        self.0 = rest;
        Ok(head)
    }

    pub fn byte(&mut self) -> Result<u8, String> {
        Ok(self.take(1)?[0])
    }

    fn expect(&mut self, want: u8) -> Result<(), String> {
        if self.byte()? == want { Ok(()) } else { Err("it holds no new row".to_string()) }
    }

    fn u16(&mut self) -> Result<u16, String> {
        Ok(self.take(2)?.iter().fold(0, |n, b| n << 8 | *b as u16))
    }

    fn u32(&mut self) -> Result<u32, String> {
        Ok(self.take(4)?.iter().fold(0, |n, b| n << 8 | *b as u32))
    }

    pub fn u64(&mut self) -> Result<u64, String> {
        Ok(self.take(8)?.iter().fold(0, |n, b| n << 8 | *b as u64))
    }

    fn text(&mut self) -> Result<&'a str, String> {
        let end = self.0.iter().position(|b| *b == 0).ok_or("a name has no end")?;
        let name = self.take(end)?;
        self.take(1)?;
        std::str::from_utf8(name).map_err(|e| e.to_string())
    }

    fn tuple(&mut self) -> Result<Tuple<'a>, String> {
        let count = self.u16()?;
        (0..count)
            .map(|_| match self.byte()? {
                b'n' => Ok(Field::Null),
                b'u' => Ok(Field::Unchanged),
                b't' => {
                    let length = self.u32()? as usize;
                    std::str::from_utf8(self.take(length)?).map(Field::Text).map_err(|e| e.to_string())
                }
                other => Err(format!("a value has the unknown form '{}'", other.escape_ascii())),
            })
            .collect()
    }
}
