// The events of one collection as text. Connections that copy every field share one text; a
// connection with a choice of its own gets one that never held the fields it leaves out.
use crate::bridge::Route;
use crate::columns::ColumnChoice;
use std::sync::Arc;

#[derive(Default)]
struct View {
    choice: Option<Arc<ColumnChoice>>,
    /// events joined with commas, one entry for each message
    groups: Vec<Vec<u8>>,
    in_last: usize,
}

#[derive(Default)]
pub(crate) struct Views {
    pub(crate) routes: Vec<Route>,
    views: Vec<View>,
    /// for each route the view it gets
    of_route: Vec<usize>,
}

impl Views {
    /// The routes are kept, so that a text is sent only to the connections it was written for.
    pub(crate) fn new(routes: Vec<Route>) -> Self {
        let mut out = Self::default();
        for route in &routes {
            let at = match route.choice {
                None => out.views.iter().position(|v| v.choice.is_none()),
                Some(_) => None,
            };
            out.of_route.push(at.unwrap_or(out.views.len()));
            if at.is_none() {
                out.views.push(View { choice: route.choice.clone(), ..View::default() });
            }
        }
        out.routes = routes;
        out
    }

    pub(crate) fn choices(&self) -> impl Iterator<Item = Option<&ColumnChoice>> {
        self.views.iter().map(|v| v.choice.as_deref())
    }

    /// Calls `write` once for each view with the place where the next event goes.
    pub(crate) fn add(&mut self, per_message: usize, mut write: impl FnMut(usize, Option<&ColumnChoice>, &mut Vec<u8>)) {
        for (i, view) in self.views.iter_mut().enumerate() {
            match view.groups.last_mut() {
                Some(last) if view.in_last < per_message => last.push(b','),
                _ => {
                    view.groups.push(Vec::with_capacity(per_message.min(512) * 700));
                    view.in_last = 0;
                }
            }
            view.in_last += 1;
            write(i, view.choice.as_deref(), view.groups.last_mut().expect("a group was just added"));
        }
    }

    pub(crate) fn messages(&self) -> impl Iterator<Item = (&Route, &[u8])> {
        self.routes.iter().zip(&self.of_route).flat_map(|(route, view)| self.views[*view].groups.iter().map(move |g| (route, g.as_slice())))
    }
}
