// The documents of one query. Read from a secondary, they are at least as new as the primary was
// when the query began: a member that is behind would otherwise give documents from before the
// place where the log is read from, and what happened in between would be missing.
use mongodb::bson::{doc, Document, RawDocument, RawDocumentBuf};
use mongodb::error::Error;
use mongodb::sync::{Client, ClientSession, Collection, Cursor, SessionCursor};

pub(super) enum Documents {
    Plain(Cursor<RawDocumentBuf>),
    Fresh(Box<(SessionCursor<RawDocumentBuf>, ClientSession)>),
}

impl Documents {
    pub(super) fn find(client: &Client, coll: &Collection<RawDocumentBuf>, filter: Document, batch: u32, secondaries: bool) -> Result<Self, Error> {
        let find = coll.find(filter).sort(doc! {"_id": 1}).batch_size(batch);
        if !secondaries {
            return find.run().map(Self::Plain);
        }
        let mut session = client.start_session().causal_consistency(true).run()?;
        // Always answered by the primary. The session then waits for its time everywhere.
        client.database("admin").run_command(doc! {"ping": 1}).session(&mut session).run()?;
        let cursor = find.session(&mut session).run()?;
        Ok(Self::Fresh(Box::new((cursor, session))))
    }

    pub(super) fn advance(&mut self) -> Result<bool, Error> {
        match self {
            Self::Plain(cursor) => cursor.advance(),
            Self::Fresh(both) => both.0.advance(&mut both.1),
        }
    }

    pub(super) fn current(&self) -> &RawDocument {
        match self {
            Self::Plain(cursor) => cursor.current(),
            Self::Fresh(both) => both.0.current(),
        }
    }
}
