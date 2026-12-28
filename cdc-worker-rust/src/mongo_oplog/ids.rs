// Document `_id` handling for the oplog reader: partition hash, lookup key and
// BSON value, without allocating on the hot path (the first version built a
// String key and cloned a Bson per update).
use mongodb::bson::raw::RawBsonRef;
use mongodb::bson::{oid::ObjectId, Bson};
use std::hash::{Hash, Hasher};

#[derive(Clone, Debug)]
pub(crate) enum IdVal {
    /// Int32 and Int64 normalise here (the same number is the same `_id`).
    I64(i64),
    Oid([u8; 12]),
    Str(String),
    /// Exotic `_id` types (compound documents, dates, decimals...): (debug repr used as identity, value)
    Other(String, Bson),
}

impl PartialEq for IdVal {
    fn eq(&self, o: &Self) -> bool {
        match (self, o) {
            (IdVal::I64(a), IdVal::I64(b)) => a == b,
            (IdVal::Oid(a), IdVal::Oid(b)) => a == b,
            (IdVal::Str(a), IdVal::Str(b)) => a == b,
            (IdVal::Other(a, _), IdVal::Other(b, _)) => a == b,
            _ => false,
        }
    }
}
impl Eq for IdVal {}
impl Hash for IdVal {
    fn hash<H: Hasher>(&self, h: &mut H) {
        match self {
            IdVal::I64(i) => {
                0u8.hash(h);
                i.hash(h)
            }
            IdVal::Oid(o) => {
                1u8.hash(h);
                o.hash(h)
            }
            IdVal::Str(s) => {
                2u8.hash(h);
                s.hash(h)
            }
            IdVal::Other(k, _) => {
                3u8.hash(h);
                k.hash(h)
            }
        }
    }
}

impl IdVal {
    pub(crate) fn from_raw(r: RawBsonRef) -> Option<IdVal> {
        Some(match r {
            RawBsonRef::Int32(i) => IdVal::I64(i as i64),
            RawBsonRef::Int64(i) => IdVal::I64(i),
            RawBsonRef::ObjectId(o) => IdVal::Oid(o.bytes()),
            RawBsonRef::String(s) => IdVal::Str(s.to_string()),
            other => {
                let b = Bson::try_from(other.to_raw_bson()).ok()?;
                IdVal::Other(format!("{:?}", b), b)
            }
        })
    }

    pub(crate) fn to_bson(&self) -> Bson {
        match self {
            IdVal::I64(i) => Bson::Int64(*i),
            IdVal::Oid(b) => Bson::ObjectId(ObjectId::from_bytes(*b)),
            IdVal::Str(s) => Bson::String(s.clone()),
            IdVal::Other(_, b) => b.clone(),
        }
    }

    /// Stable partition hash (FNV-1a + avalanche): all events of one `_id` go to one worker.
    pub(crate) fn partition_hash(&self) -> u64 {
        let mut h: u64 = 0xcbf29ce484222325;
        let mut feed = |b: &[u8]| {
            for x in b {
                h ^= *x as u64;
                h = h.wrapping_mul(0x100000001b3);
            }
        };
        match self {
            IdVal::I64(i) => feed(&i.to_le_bytes()),
            IdVal::Oid(o) => feed(o),
            IdVal::Str(s) => feed(s.as_bytes()),
            IdVal::Other(k, _) => feed(k.as_bytes()),
        }
        h ^= h >> 33;
        h = h.wrapping_mul(0xff51afd7ed558ccd);
        h ^= h >> 33;
        h
    }
}
