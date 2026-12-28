// Cuts a collection's `_id` space into ranges that can be read in parallel.
use crate::position::KeyRange;
use mongodb::bson::{doc, oid::ObjectId, Bson, Document};
use mongodb::sync::Database;

/// Comparable `_id` of the supported homogeneous kinds. Ordering matches MongoDB's for one type:
/// numbers numerically (int32/int64 are one bracket), ObjectId by bytes, strings by UTF-8 bytes.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub(crate) enum Key {
    Num(i64),
    Oid([u8; 12]),
    Str(String),
}

impl Key {
    fn from_bson(b: &Bson) -> Option<Key> {
        match b {
            Bson::Int32(i) => Some(Key::Num(*i as i64)),
            Bson::Int64(i) => Some(Key::Num(*i)),
            Bson::ObjectId(o) => Some(Key::Oid(o.bytes())),
            Bson::String(s) => Some(Key::Str(s.clone())),
            _ => None,
        }
    }
    pub(crate) fn to_bson(&self) -> Bson {
        match self {
            Key::Num(i) => Bson::Int64(*i),
            Key::Oid(b) => Bson::ObjectId(ObjectId::from_bytes(*b)),
            Key::Str(s) => Bson::String(s.clone()),
        }
    }
    /// the $type alias of this key's BSON type bracket
    fn type_alias(&self) -> &'static str {
        match self {
            Key::Num(_) => "number",
            Key::Oid(_) => "objectId",
            Key::Str(_) => "string",
        }
    }
}

/// Boundaries (sorted, unique) that cut the sampled `_id`s into about `ranges` equally populated ranges.
/// Empty when there is nothing to split on or the sample mixes `_id` types (then one range is used).
pub(crate) fn split_points(sample: &[Bson], ranges: usize) -> Vec<Key> {
    let mut keys: Vec<Key> = Vec::with_capacity(sample.len());
    for b in sample {
        match Key::from_bson(b) {
            Some(k) => keys.push(k),
            None => return Vec::new(),
        }
    }
    if keys.is_empty() || ranges < 2 || keys.iter().any(|k| std::mem::discriminant(k) != std::mem::discriminant(&keys[0])) {
        return Vec::new();
    }
    keys.sort_unstable();
    keys.dedup();
    let n = keys.len();
    let mut out: Vec<Key> = Vec::new();
    for i in 1..ranges {
        let k = &keys[(i * n / ranges).min(n - 1)];
        // a boundary equal to the smallest key would make an empty first range
        if *k != keys[0] && out.last() != Some(k) {
            out.push(k.clone());
        }
    }
    out
}

/// One unit of scan work.
#[derive(Clone, Debug, PartialEq)]
pub(crate) enum RangeSpec {
    /// the whole collection (small collections)
    All,
    /// `lo <= _id < hi` (None = unbounded on that side, within the type bracket of the boundaries)
    Between(Option<Key>, Option<Key>),
    /// `_id` between two values a person gave, both included
    Part(Option<Bson>, Option<Bson>),
    /// documents whose `_id` is NOT of the sampled type (so a stray type can never be missed)
    Stray(&'static str),
}

pub(crate) fn make_ranges(points: &[Key]) -> Vec<RangeSpec> {
    if points.is_empty() {
        return vec![RangeSpec::All];
    }
    let mut out = Vec::with_capacity(points.len() + 2);
    let mut lo: Option<Key> = None;
    for p in points {
        out.push(RangeSpec::Between(lo.take(), Some(p.clone())));
        lo = Some(p.clone());
    }
    out.push(RangeSpec::Between(lo, None));
    out.push(RangeSpec::Stray(points[0].type_alias()));
    out
}

/// MongoDB filter for a range, resuming after `after` (the last `_id` already handed to Redis).
pub(crate) fn range_filter(spec: &RangeSpec, after: Option<&Bson>) -> Document {
    match spec {
        RangeSpec::All => match after {
            Some(a) => doc! {"_id": {"$gt": a.clone()}},
            None => doc! {},
        },
        RangeSpec::Between(lo, hi) => {
            let mut cond = Document::new();
            match (after, lo) {
                (Some(a), _) => {
                    cond.insert("$gt", a.clone());
                }
                (None, Some(l)) => {
                    cond.insert("$gte", l.to_bson());
                }
                (None, None) => {}
            }
            if let Some(h) = hi {
                cond.insert("$lt", h.to_bson());
            }
            if cond.is_empty() {
                doc! {}
            } else {
                doc! {"_id": cond}
            }
        }
        RangeSpec::Part(from, to) => {
            let mut cond = Document::new();
            if let Some((op, value)) = after.map(|a| ("$gt", a)).or(from.as_ref().map(|f| ("$gte", f))) {
                cond.insert(op, value.clone());
            }
            if let Some(to) = to {
                cond.insert("$lte", to.clone());
            }
            doc! {"_id": cond}
        }
        // resumed from scratch (rare, tiny): `$gt` would be type-bracketed
        RangeSpec::Stray(alias) => doc! {"_id": {"$not": {"$type": *alias}}},
    }
}

/// An `_id` as a person writes it: the text of an ObjectId stands for one.
fn id_from(value: &serde_json::Value) -> Bson {
    match value.as_str() {
        Some(text) => ObjectId::parse_str(text).map_or_else(|_| Bson::String(text.to_string()), Bson::ObjectId),
        None => value.as_i64().map_or(Bson::Null, Bson::Int64),
    }
}

/// Sample `_id`s and cut the collection into ranges (one range for small collections). Also
/// returns about how many documents there are.
pub(crate) fn plan_ranges(database: &Database, coll: &str, keys: &KeyRange, threads: usize, min_split_docs: u64) -> Result<(u64, Vec<RangeSpec>), String> {
    let c = database.collection::<Document>(coll);
    let count = c.estimated_document_count().run().map_err(|e| format!("count {coll}: {e}"))?;
    if !keys.is_everything() {
        return Ok((count, vec![RangeSpec::Part(keys.from.as_ref().map(id_from), keys.to.as_ref().map(id_from))]));
    }
    if count < min_split_docs {
        return Ok((count, vec![RangeSpec::All]));
    }
    // <5% of the collection keeps $sample on the cheap random-cursor path
    let size = (count / 50).clamp(2_000, 20_000) as i64;
    let pipeline = vec![doc! {"$sample": {"size": size}}, doc! {"$project": {"_id": 1}}];
    let cur = c.aggregate(pipeline).run().map_err(|e| format!("sample {coll}: {e}"))?;
    let mut ids: Vec<Bson> = Vec::with_capacity(size as usize);
    for d in cur {
        let d = d.map_err(|e| format!("sample {coll}: {e}"))?;
        match d.get("_id") {
            Some(b) => ids.push(b.clone()),
            None => continue,
        }
    }
    Ok((count, make_ranges(&split_points(&ids, threads * 4))))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn oid(n: u8) -> Bson {
        let mut b = [0u8; 12];
        b[11] = n;
        b[0] = n / 7;
        Bson::ObjectId(ObjectId::from_bytes(b))
    }

    #[test]
    fn splits_i64_i32_mixed_numbers_into_quantiles() {
        let sample: Vec<Bson> = (0..1000i64).rev().map(|i| if i % 2 == 0 { Bson::Int32(i as i32) } else { Bson::Int64(i) }).collect();
        let pts = split_points(&sample, 4);
        assert_eq!(pts, vec![Key::Num(250), Key::Num(500), Key::Num(750)]);
        let r = make_ranges(&pts);
        assert_eq!(r.len(), 5);
        assert_eq!(r[0], RangeSpec::Between(None, Some(Key::Num(250))));
        assert_eq!(r[3], RangeSpec::Between(Some(Key::Num(750)), None));
        assert_eq!(r[4], RangeSpec::Stray("number"));
    }

    #[test]
    fn splits_object_ids_and_strings() {
        let s: Vec<Bson> = (0..200u8).map(oid).collect();
        let p = split_points(&s, 4);
        assert_eq!(p.len(), 3);
        assert!(p.windows(2).all(|w| w[0] < w[1]));
        let s: Vec<Bson> = (0..100).map(|i| Bson::String(format!("k{:03}", i))).collect();
        let p = split_points(&s, 5);
        assert_eq!(p, vec![Key::Str("k020".into()), Key::Str("k040".into()), Key::Str("k060".into()), Key::Str("k080".into())]);
        assert_eq!(make_ranges(&p).last(), Some(&RangeSpec::Stray("string")));
    }

    #[test]
    fn falls_back_to_one_range() {
        assert!(split_points(&[], 4).is_empty());
        assert_eq!(make_ranges(&[]), vec![RangeSpec::All]);
        // mixed _id types and unsupported types: no split
        assert!(split_points(&[Bson::Int32(1), Bson::String("a".into())], 4).is_empty());
        assert!(split_points(&[Bson::Double(1.5), Bson::Double(2.5)], 4).is_empty());
        // all equal / duplicates only: no empty ranges
        assert!(split_points(&vec![Bson::Int64(5); 50], 4).is_empty());
        let p = split_points(&[Bson::Int64(1), Bson::Int64(1), Bson::Int64(1), Bson::Int64(9)], 4);
        assert!(p.iter().all(|k| *k != Key::Num(1)));
    }

    #[test]
    fn ranges_tile_the_sampled_space_without_gaps() {
        let sample: Vec<Bson> = (0..5000i64).map(Bson::Int64).collect();
        let r = make_ranges(&split_points(&sample, 12));
        let mut prev_hi: Option<Key> = None;
        let mut first = true;
        for spec in r.iter().filter(|s| matches!(s, RangeSpec::Between(..))) {
            if let RangeSpec::Between(lo, hi) = spec {
                assert_eq!(*lo, prev_hi, "range starts where the previous ended");
                if first {
                    assert!(lo.is_none());
                    first = false;
                }
                prev_hi = hi.clone();
            }
        }
        assert!(prev_hi.is_none(), "last range is unbounded above");
    }

    #[test]
    fn filters_and_resume() {
        let f = range_filter(&RangeSpec::Between(Some(Key::Num(5)), Some(Key::Num(9))), None);
        assert_eq!(f, doc! {"_id": {"$gte": 5i64, "$lt": 9i64}});
        let f = range_filter(&RangeSpec::Between(Some(Key::Num(5)), Some(Key::Num(9))), Some(&Bson::Int64(7)));
        assert_eq!(f, doc! {"_id": {"$gt": 7i64, "$lt": 9i64}});
        assert_eq!(range_filter(&RangeSpec::Between(None, None), None), doc! {});
        assert_eq!(range_filter(&RangeSpec::All, None), doc! {});
        assert_eq!(range_filter(&RangeSpec::All, Some(&Bson::Int64(3))), doc! {"_id": {"$gt": 3i64}});
        let part = RangeSpec::Part(Some(id_from(&5.into())), Some(id_from(&"0123456789abcdef01234567".into())));
        assert_eq!(range_filter(&part, None).to_string(), r#"{ "_id": { "$gte": 5, "$lte": ObjectId("0123456789abcdef01234567") } }"#);
        assert_eq!(range_filter(&RangeSpec::Part(None, Some(id_from(&"b".into()))), Some(&Bson::String("a".into()))), doc! {"_id": {"$gt": "a", "$lte": "b"}});
        assert_eq!(range_filter(&RangeSpec::Stray("number"), Some(&Bson::Int64(3))), doc! {"_id": {"$not": {"$type": "number"}}});
    }
}
