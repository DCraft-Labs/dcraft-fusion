// MongoDB has no fixed schema, so the reader reports the top-level fields it has seen as the
// column list of a collection. A new field gives the list a new `schema_id` (format 2 only).
//
// Most documents of a collection look alike. Each document is reduced to a hash of its field
// names and types; only a hash that was not seen before is looked at field by field.
use crate::bridge::{Route, StagedTask};
use crate::message::{Control, Pos, Stamp};
use crate::position::SourceError;
use crate::schema::{Column, ColumnType, SchemaRegistry};
use mongodb::bson::raw::RawDocument;
use mongodb::bson::spec::ElementType;
use rustc_hash::{FxHashSet, FxHasher};
use std::collections::HashMap;
use std::hash::Hasher;
use std::sync::{Arc, Mutex};

pub(crate) const MONGO_KEY: &str = "_id";

/// None for null: it says nothing about the type.
pub(crate) fn column_type(t: ElementType) -> Option<ColumnType> {
    Some(match t {
        ElementType::Null | ElementType::Undefined => return None,
        ElementType::Boolean => ColumnType::Boolean,
        // The same field often mixes both widths, so both are reported as long.
        ElementType::Int32 | ElementType::Int64 => ColumnType::Long,
        ElementType::Double => ColumnType::Double,
        ElementType::DateTime => ColumnType::Timestamptz,
        ElementType::Binary => ColumnType::Binary,
        ElementType::EmbeddedDocument => ColumnType::Struct,
        ElementType::Array => ColumnType::List,
        // Decimal128 has no fixed scale, so it travels as text, like every other type.
        _ => ColumnType::String,
    })
}

/// The document shapes one thread already reported, and the ids that cover them.
#[derive(Default)]
pub(crate) struct KnownShapes {
    shapes: FxHashSet<u64>,
    ids: HashMap<String, i64>, // connection -> schema_id
}

impl KnownShapes {
    pub(crate) fn schema_id(&self, connection_id: &str) -> i64 {
        self.ids.get(connection_id).copied().unwrap_or(0)
    }
}

/// Fields of documents whose shape is new to this thread.
#[derive(Default)]
pub(crate) struct NewShapes {
    shapes: Vec<u64>,
    columns: Vec<Column>,
}

impl NewShapes {
    /// Looks at one document. An error means that its bytes are damaged.
    pub(crate) fn observe(&mut self, known: Option<&KnownShapes>, d: &RawDocument) -> Result<(), String> {
        let mut h = FxHasher::default();
        for field in d.iter() {
            let (name, value) = field.map_err(|e| format!("damaged document: {e}"))?;
            h.write(name.as_bytes());
            h.write_u8(value.element_type() as u8);
        }
        let shape = h.finish();
        if known.is_some_and(|k| k.shapes.contains(&shape)) || self.shapes.contains(&shape) {
            return Ok(());
        }
        for (name, value) in d.iter().flatten() {
            if let Some(kind) = column_type(value.element_type()) {
                merge(&mut self.columns, Column::new(name, kind, name != MONGO_KEY));
            }
        }
        self.shapes.push(shape);
        Ok(())
    }

    pub(crate) fn is_empty(&self) -> bool {
        self.shapes.is_empty()
    }
}

/// Adds a column unless the name is there already. The first type stays: a value of another
/// type is a misfit, which the sink stores beside the row.
fn merge(columns: &mut Vec<Column>, c: Column) -> bool {
    if columns.iter().any(|have| have.name == c.name) {
        return false;
    }
    columns.push(c);
    true
}

#[derive(Default)]
struct CollectionSchema {
    seeded: bool,
    columns: Vec<Column>,
    ids: HashMap<String, i64>,
}

/// The column lists of one source, shared by its threads.
pub(crate) struct SchemaBook {
    registry: Arc<SchemaRegistry>,
    epoch: u64,
    collections: Mutex<HashMap<String, CollectionSchema>>,
}

impl SchemaBook {
    pub(crate) fn new(registry: Arc<SchemaRegistry>, epoch: u64) -> Self {
        Self { registry, epoch, collections: Mutex::new(HashMap::new()) }
    }

    pub(crate) fn epoch(&self) -> u64 {
        self.epoch
    }

    /// Adds the fields of `new` and returns the whole list, for a reader that registers it itself.
    pub(crate) fn columns(&self, known: &mut KnownShapes, new: &NewShapes, db: &str, coll: &str, routes: &[Route]) -> Result<Vec<Column>, String> {
        let mut all = self.collections.lock().unwrap();
        let entry = all.entry(coll.to_string()).or_default();
        self.seed(entry, db, coll, routes)?;
        for c in &new.columns {
            if merge(&mut entry.columns, c.clone()) {
                entry.ids.clear(); // they stand for the shorter list
            }
        }
        known.shapes.extend(&new.shapes);
        Ok(entry.columns.clone())
    }

    /// Starts from what was registered before, so a restart does not begin a new list.
    fn seed(&self, entry: &mut CollectionSchema, db: &str, coll: &str, routes: &[Route]) -> Result<(), String> {
        if !entry.seeded {
            for route in routes {
                for c in self.registry.latest(&route.connection_id, db, coll)? {
                    // The connection was told the names of its own choice.
                    let name = route.choice.as_ref().map_or(Some(c.name.as_str()), |choice| choice.source_of(&c.name)).map(str::to_string);
                    if let Some(name) = name {
                        merge(&mut entry.columns, Column { name, ..c });
                    }
                }
            }
            entry.seeded = true;
        }
        Ok(())
    }

    /// Makes sure every route has a schema_id that covers `new`. A changed list is announced
    /// through `send` before any thread can use the new id: the lock is held until `send` returns.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn cover(
        &self,
        known: &mut KnownShapes,
        new: &NewShapes,
        db: &str,
        coll: &str,
        routes: &[Route],
        pos: Pos,
        safe_pos: Pos,
        send: impl FnOnce(&[StagedTask]),
    ) -> Result<(), SourceError> {
        if new.is_empty() && routes.iter().all(|r| known.ids.contains_key(&r.connection_id)) {
            return Ok(());
        }
        let mut all = self.collections.lock().unwrap();
        let entry = all.entry(coll.to_string()).or_default();
        self.seed(entry, db, coll, routes)?;
        let mut columns = entry.columns.clone();
        for c in &new.columns {
            merge(&mut columns, c.clone());
        }
        let changed = columns.len() != entry.columns.len();
        let keys = [MONGO_KEY.to_string()];
        let mut ids = entry.ids.clone();
        let mut announcements = Vec::new();
        for route in routes {
            if !changed && ids.contains_key(&route.connection_id) {
                continue;
            }
            let chosen = match &route.choice {
                Some(choice) => Some(choice.apply(&columns, &keys).map_err(|e| SourceError::Stop(format!("{db}.{coll} of connection {}: {e}", route.connection_id)))?),
                None => None,
            };
            let id = self.registry.register(&route.connection_id, db, coll, chosen.as_deref().unwrap_or(&columns), &keys, self.epoch, pos)?;
            if ids.insert(route.connection_id.clone(), id) != Some(id) {
                let stamp = Stamp { schema_id: id, epoch: self.epoch, safe_pos, snapshot: false };
                announcements.extend(route.control_task(Control::SchemaChange, &stamp, pos[0] as i64 * 1000));
            }
        }
        if !announcements.is_empty() {
            send(&announcements);
        }
        entry.columns = columns;
        entry.ids = ids;
        known.ids = entry.ids.clone();
        known.shapes.extend(&new.shapes);
        Ok(())
    }
}

/// Every MongoDB document is keyed by `_id`, whatever columns the connection was set up with:
/// a delete carries nothing else.
pub(crate) fn keyed_by_id(routes: &[Route]) -> Vec<Route> {
    let key = [MONGO_KEY.to_string()];
    routes.iter().map(|r| if r.primary_keys == key { r.clone() } else { r.with_keys(&key) }).collect()
}
