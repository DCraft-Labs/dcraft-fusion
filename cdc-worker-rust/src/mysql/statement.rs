// The SQL statements that appear in a row-based log: transaction marks, table changes, and
// statements that change rows without logging them as rows.

#[derive(Debug, PartialEq)]
pub enum Statement {
    Begin,
    /// COMMIT or ROLLBACK: the transaction ends here
    End,
    XaStart(String),
    XaCommit(String),
    XaRollback(String),
    /// TRUNCATE of (schema if named, table)
    Truncate(Option<String>, String),
    /// ALTER, CREATE, DROP or RENAME of a table
    TableChange,
    /// Rows changed by a statement, which this reader cannot follow
    RowChange,
    /// Savepoints and other marks inside a transaction
    Mark,
    /// Anything else: users, grants, views, indexes, procedures. Ends the transaction, too
    Other,
}

pub fn parse(sql: &str) -> Statement {
    let sql = strip_comments(sql);
    let mut words = sql.split_whitespace();
    let first = words.next().unwrap_or("").trim_end_matches(';').to_uppercase();
    let second = words.next().unwrap_or("").trim_end_matches(';').to_uppercase();
    let rest = |n: usize| sql.split_whitespace().skip(n).collect::<Vec<_>>().join(" ").to_lowercase();
    match first.as_str() {
        "BEGIN" => Statement::Begin,
        "START" if second == "TRANSACTION" => Statement::Begin,
        "COMMIT" => Statement::End,
        "ROLLBACK" if second == "TO" => Statement::Mark,
        "ROLLBACK" => Statement::End,
        "SAVEPOINT" | "RELEASE" => Statement::Mark,
        "XA" => match second.as_str() {
            "START" | "BEGIN" => Statement::XaStart(rest(2)),
            "COMMIT" => Statement::XaCommit(rest(2).trim_end_matches("one phase").trim().to_string()),
            "ROLLBACK" => Statement::XaRollback(rest(2)),
            _ => Statement::Mark, // XA END
        },
        "TRUNCATE" => {
            let after = sql[first.len()..].trim_start();
            let name = if second == "TABLE" { after["TABLE".len()..].trim_start() } else { after };
            match table_name(name) {
                Some((schema, table)) => Statement::Truncate(schema, table),
                None => Statement::Other,
            }
        }
        "INSERT" | "UPDATE" | "DELETE" | "REPLACE" | "LOAD" => Statement::RowChange,
        "ALTER" | "DROP" | "RENAME" if second == "TABLE" || second == "TABLES" => Statement::TableChange,
        "ALTER" if matches!(second.as_str(), "ONLINE" | "IGNORE") => Statement::TableChange,
        "CREATE" if second == "TABLE" || (second == "OR" && rest(2).starts_with("replace table")) => Statement::TableChange,
        _ => Statement::Other,
    }
}

/// Removes comments in front of the statement. `/*!40000 ... */` holds SQL that MySQL runs.
fn strip_comments(mut sql: &str) -> String {
    loop {
        sql = sql.trim_start();
        if let Some(rest) = sql.strip_prefix("/*!") {
            let body = rest.trim_start_matches(|c: char| c.is_ascii_digit());
            return match body.split_once("*/") {
                Some((inside, after)) => format!("{} {}", inside.trim(), after.trim()),
                None => body.to_string(),
            };
        }
        let end = if sql.starts_with("/*") {
            sql.find("*/").map(|i| i + 2)
        } else if sql.starts_with("-- ") || sql.starts_with('#') {
            sql.find('\n').map(|i| i + 1)
        } else {
            return sql.to_string();
        };
        match end {
            Some(i) => sql = &sql[i..],
            None => return String::new(),
        }
    }
}

/// `schema`.`table`, with or without quotes and schema.
fn table_name(text: &str) -> Option<(Option<String>, String)> {
    let (first, rest) = identifier(text)?;
    match rest.trim_start().strip_prefix('.') {
        Some(rest) => Some((Some(first), identifier(rest.trim_start())?.0)),
        None => Some((None, first)),
    }
}

fn identifier(text: &str) -> Option<(String, &str)> {
    if let Some(quoted) = text.strip_prefix('`') {
        let mut name = String::new();
        let mut rest = quoted;
        loop {
            let (part, after) = rest.split_once('`')?;
            name.push_str(part);
            match after.strip_prefix('`') {
                Some(more) => {
                    name.push('`');
                    rest = more;
                }
                None => return Some((name, after)),
            }
        }
    }
    let end = text.find(|c: char| c.is_whitespace() || matches!(c, '.' | ';' | '/')).unwrap_or(text.len());
    (end > 0).then(|| (text[..end].to_string(), &text[end..]))
}

/// The table that an ALTER TABLE changes, and the columns that it gives another name: (old, new).
pub fn renamed_columns(sql: &str) -> Option<(Option<String>, String, Vec<(String, String)>)> {
    let sql = strip_comments(sql);
    let mut rest = after_word(&sql, "ALTER")?;
    for word in ["ONLINE", "IGNORE"] {
        rest = after_word(rest, word).unwrap_or(rest);
    }
    rest = after_word(rest, "TABLE")?;
    rest = after_words(rest, &["IF", "EXISTS"]);
    let (schema, table) = table_name(rest)?;
    let renamed = clauses(rest).into_iter().enumerate().filter_map(|(i, clause)| {
        // The first one still begins with the name of the table.
        let clause = if i == 0 { after_table_name(clause)? } else { clause.trim_start() };
        let (body, by_statement) = match after_word(clause, "CHANGE") {
            Some(body) => (body, false),
            None => (after_word(after_word(clause, "RENAME")?, "COLUMN")?, true),
        };
        let body = after_words(after_word(body, "COLUMN").unwrap_or(body), &["IF", "EXISTS"]);
        let (old, body) = identifier(body)?;
        let body = if by_statement { after_word(body.trim_start(), "TO")? } else { body.trim_start() };
        let new = identifier(body)?.0;
        let bare = |name: String| name.trim_matches('"').to_string();
        Some((bare(old), bare(new)))
    });
    let renamed = renamed.filter(|(old, new)| old != new).collect();
    Some((schema, table, renamed))
}

/// What follows `word`, when the text begins with it.
fn after_word<'a>(text: &'a str, word: &str) -> Option<&'a str> {
    let text = text.trim_start();
    let rest = text.get(word.len()..).filter(|_| text[..word.len()].eq_ignore_ascii_case(word))?;
    rest.starts_with(|c: char| c.is_whitespace() || c == '`').then(|| rest.trim_start())
}

fn after_words<'a>(text: &'a str, words: &[&str]) -> &'a str {
    words.iter().try_fold(text, |rest, word| after_word(rest, word)).unwrap_or(text)
}

fn after_table_name(text: &str) -> Option<&str> {
    let (_, rest) = identifier(text)?;
    match rest.trim_start().strip_prefix('.') {
        Some(rest) => Some(identifier(rest.trim_start())?.1.trim_start()),
        None => Some(rest.trim_start()),
    }
}

/// The parts between commas that are neither quoted nor in brackets.
fn clauses(text: &str) -> Vec<&str> {
    let (mut parts, mut from, mut depth, mut quote) = (Vec::new(), 0, 0i32, None);
    for (i, c) in text.char_indices() {
        match (quote, c) {
            (Some(q), _) if c == q => quote = None,
            (Some(_), _) => {}
            (None, '\'' | '"' | '`') => quote = Some(c),
            (None, '(') => depth += 1,
            (None, ')') => depth -= 1,
            (None, ',') if depth == 0 => {
                parts.push(&text[from..i]);
                from = i + 1;
            }
            _ => {}
        }
    }
    parts.push(&text[from..]);
    parts
}

/// Whether the statement names this table. Used to decide if a statement concerns us, so it
/// rather says yes once too often.
pub fn names_table(sql: &str, table: &str) -> bool {
    let (sql, table) = (sql.to_lowercase(), table.to_lowercase());
    let part_of_name = |c: char| c.is_alphanumeric() || c == '_' || c == '$';
    sql.match_indices(&table).any(|(i, _)| {
        !sql[..i].chars().next_back().is_some_and(part_of_name) && !sql[i + table.len()..].chars().next().is_some_and(part_of_name)
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn renamed(sql: &str) -> Vec<(String, String)> {
        renamed_columns(sql).map(|(_, _, r)| r).unwrap_or_default()
    }

    fn pair(old: &str, new: &str) -> (String, String) {
        (old.to_string(), new.to_string())
    }

    #[test]
    fn finds_renamed_columns() {
        assert_eq!(renamed("ALTER TABLE orders RENAME COLUMN total TO amount"), [pair("total", "amount")]);
        assert_eq!(renamed("alter table `shop`.`or,ders` change `to tal` `a``b` decimal(10,2) comment 'x, change c d', rename column c to d;"), [pair("to tal", "a`b"), pair("c", "d")]);
        assert_eq!(renamed("/* by hand */ ALTER IGNORE TABLE IF EXISTS t ADD e INT, CHANGE COLUMN a b INT, CHANGE c c BIGINT"), [pair("a", "b")]);
        assert_eq!(renamed_columns("ALTER TABLE shop.orders CHANGE a b INT").unwrap().0.as_deref(), Some("shop"));
    }

    #[test]
    fn other_statements_rename_no_column() {
        for sql in ["ALTER TABLE t RENAME TO u", "ALTER TABLE t RENAME INDEX a TO b", "ALTER TABLE t ADD changed INT", "RENAME TABLE a TO b", "ALTER TABLE t MODIFY a BIGINT", "ALTER TABLE", "é"] {
            assert!(renamed(sql).is_empty(), "{sql}");
        }
    }
}
