// How gently a first load reads the source.
use crate::sources::SourceAssignment;
use std::time::Duration;

const LONGEST: Duration = Duration::from_secs(30); // MySQL gives up on a reader that waits for a minute

#[derive(Clone, Copy, Debug, Default)]
pub struct Pace {
    /// between two pages, always
    pause: Duration,
    /// a page that took this long shows that the source is busy; then the pause is as long as the page took
    slow: Option<Duration>,
}

impl Pace {
    pub fn of(source: &SourceAssignment) -> Self {
        Self { pause: Duration::from_millis(source.page_pause_ms), slow: source.slow_page_ms.map(Duration::from_millis) }
    }

    /// How long to wait after a page that the source needed `took` for.
    pub fn after(&self, took: Duration) -> Duration {
        let busy = self.slow.is_some_and(|slow| took >= slow);
        if busy { self.pause.max(took).min(LONGEST) } else { self.pause.min(LONGEST) }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_busy_source_gets_longer_pauses() {
        let ms = Duration::from_millis;
        assert_eq!(Pace::default().after(ms(5_000)), ms(0));
        let pace = Pace { pause: ms(100), slow: Some(ms(1_000)) };
        assert_eq!([pace.after(ms(10)), pace.after(ms(1_000)), pace.after(ms(600_000))], [ms(100), ms(1_000), LONGEST]);
    }
}
