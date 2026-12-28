// Which columns of a table a connection copies, and under which names.
//
// A column that is left out must not leave this process: every place that turns a row or a
// column list into a message goes through here.
use crate::message::WriteJson;
use crate::pipeline::Row;
use crate::schema::Column;
use serde::Deserialize;
use std::collections::{HashMap, HashSet};

/// The choice as the control plane sends it with a route.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct ColumnChoice {
    /// Names at the source. None: every column, also one that is added later.
    #[serde(default)]
    pub columns: Option<HashSet<String>>,
    /// Name at the source to name at the destination.
    #[serde(default)]
    pub renames: HashMap<String, String>,
    /// Columns that were copied earlier and no longer are. They are sent as null, so that
    /// loading the table again empties them at the destination.
    #[serde(default)]
    pub emptied: Vec<Column>,
}

impl ColumnChoice {
    pub fn is_everything(&self) -> bool {
        self.columns.is_none() && self.renames.is_empty() && self.emptied.is_empty()
    }

    pub fn copies(&self, column: &str) -> bool {
        self.columns.as_ref().is_none_or(|chosen| chosen.contains(column))
    }

    pub fn name_of<'a>(&'a self, column: &'a str) -> &'a str {
        self.renames.get(column).map_or(column, String::as_str)
    }

    /// The column list the connection is told about. An error is a choice that cannot be carried out.
    pub fn apply(&self, columns: &[Column], keys: &[String]) -> Result<Vec<Column>, String> {
        for key in keys {
            if !self.copies(key) {
                return Err(format!("the key column '{key}' is left out, but rows cannot be told apart without it"));
            }
            if self.name_of(key) != key {
                return Err(format!("the key column '{key}' cannot be renamed"));
            }
        }
        let mut out: Vec<Column> = Vec::with_capacity(columns.len() + self.emptied.len());
        let mut names = HashSet::new();
        for c in columns.iter().filter(|c| self.copies(&c.name)) {
            let name = self.name_of(&c.name);
            if !names.insert(name.to_lowercase()) && !self.renames.is_empty() {
                return Err(format!("two columns would both be called '{name}' at the destination. Choose another name for one of them"));
            }
            out.push(Column { name: name.to_string(), ..c.clone() });
        }
        for c in &self.emptied {
            if names.insert(c.name.to_lowercase()) {
                out.push(Column { nullable: true, ..c.clone() });
            }
        }
        Ok(out)
    }

    /// The source column behind a name at the destination, if this choice copies one to it.
    pub fn source_of<'a>(&'a self, name: &'a str) -> Option<&'a str> {
        let renamed = self.renames.iter().find(|(_, to)| to.as_str() == name).map(|(from, _)| from.as_str());
        renamed.or_else(|| (!self.renames.contains_key(name)).then_some(name)).filter(|from| self.copies(from))
    }

    /// The names to send as null for a row in which `has` tells whether a source column is present.
    pub fn nulls<'a>(&'a self, has: impl Fn(&str) -> bool + 'a) -> impl Iterator<Item = &'a str> + 'a {
        self.emptied.iter().map(|c| c.name.as_str()).filter(move |name| {
            let same = |other: &str| other.eq_ignore_ascii_case(name);
            let from_rename = self.renames.iter().any(|(from, to)| same(to) && self.copies(from) && has(from));
            let as_it_is = self.copies(name) && !self.renames.contains_key(*name) && has(name);
            !from_rename && !as_it_is
        })
    }
}

/// The chosen columns of a row, as the `after` of an event.
pub struct ChosenRow<'a>(pub &'a Row, pub &'a ColumnChoice);

impl WriteJson for ChosenRow<'_> {
    fn write_json(&self, out: &mut Vec<u8>) {
        let Self(row, choice) = self;
        out.push(b'{');
        let mut first = true;
        let mut name = |out: &mut Vec<u8>, name: &str| {
            if !std::mem::take(&mut first) {
                out.push(b',');
            }
            let _ = serde_json::to_writer(&mut *out, name);
            out.push(b':');
        };
        for (column, value) in row.iter().filter(|(column, _)| choice.copies(column)) {
            name(out, choice.name_of(column));
            let _ = serde_json::to_writer(&mut *out, value);
        }
        for column in choice.nulls(|c| row.contains_key(c)) {
            name(out, column);
            out.extend_from_slice(b"null");
        }
        out.push(b'}');
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::schema::ColumnType;
    use serde_json::{json, Value};

    fn choice(v: Value) -> ColumnChoice {
        serde_json::from_value(v).unwrap()
    }

    fn text(name: &str) -> Column {
        Column::new(name, ColumnType::String, false)
    }

    fn sent(row: Value, c: &ColumnChoice) -> Value {
        let mut out = Vec::new();
        ChosenRow(row.as_object().unwrap(), c).write_json(&mut out);
        serde_json::from_slice(&out).unwrap()
    }

    #[test]
    fn a_column_that_is_left_out_is_in_neither_the_row_nor_the_column_list() {
        let c = choice(json!({"columns": ["id", "mail"], "renames": {"mail": "email"}}));
        let row = json!({"id": 1, "mail": "a@b", "national_id": "secret", "added_later": 5});
        assert_eq!(sent(row, &c), json!({"id": 1, "email": "a@b"}));
        let names: Vec<_> = c.apply(&[text("id"), text("mail"), text("national_id")], &["id".into()]).unwrap().into_iter().map(|c| c.name).collect();
        assert_eq!(names, ["id", "email"]);
    }

    #[test]
    fn a_column_that_was_copied_before_is_sent_as_null() {
        let c = choice(json!({"columns": ["id", "b"], "renames": {"b": "a"}, "emptied": [
            {"name": "ssn", "type": "string", "nullable": false}, {"name": "a", "type": "string", "nullable": true}, {"name": "b", "type": "string", "nullable": true}]}));
        assert_eq!(sent(json!({"id": 1, "b": 2, "ssn": "secret", "a": 3}), &c), json!({"id": 1, "a": 2, "ssn": null, "b": null}));
        let columns = c.apply(&[text("id"), text("a"), text("b"), text("ssn")], &["id".into()]).unwrap();
        assert_eq!(columns.iter().map(|c| c.name.as_str()).collect::<Vec<_>>(), ["id", "a", "ssn", "b"]);
        assert!(columns[2].nullable, "a column that becomes null must allow it");
        assert_eq!((c.source_of("a"), c.source_of("b"), c.source_of("ssn")), (Some("b"), None, None));
    }

    #[test]
    fn a_choice_that_cannot_be_carried_out_is_an_error() {
        let columns = [text("id"), text("a"), text("b")];
        let keys = ["id".to_string()];
        assert!(choice(json!({"columns": ["a"]})).apply(&columns, &keys).unwrap_err().contains("left out"));
        assert!(choice(json!({"renames": {"id": "key"}})).apply(&columns, &keys).unwrap_err().contains("renamed"));
        assert!(choice(json!({"renames": {"a": "B"}})).apply(&columns, &keys).unwrap_err().contains("two columns"));
        assert!(choice(json!({"columns": ["id", "a"], "renames": {"a": "b"}})).apply(&columns, &keys).is_ok());
        assert!(choice(json!({})).is_everything());
    }
}
