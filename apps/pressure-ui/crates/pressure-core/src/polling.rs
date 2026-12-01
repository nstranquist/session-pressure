use std::time::Duration;

use crate::models::{PressureBoard, PressureLevel, Section};

/// Maximum age before a full status hydration (trees, consumers, coverage) is
/// requested again on an active full-status pane.
pub const FULL_STATUS_MAX_AGE: Duration = Duration::from_secs(90);

/// Board polling interval while the window is inactive or occluded.
pub const INACTIVE_BOARD_POLL_INTERVAL: Duration = Duration::from_secs(60);

/// Work Queue focus polling intervals (active busy, active idle, inactive).
pub const WORK_FOCUS_BUSY_INTERVAL: Duration = Duration::from_millis(4_500);
pub const WORK_FOCUS_IDLE_INTERVAL: Duration = Duration::from_secs(18);
pub const WORK_FOCUS_INACTIVE_INTERVAL: Duration = Duration::from_secs(45);

/// Secondary Work Queue read throttles.
pub const WORK_HEADROOM_MIN_INTERVAL: Duration = Duration::from_secs(9);
pub const WORK_PLACEMENT_NORMAL_INTERVAL: Duration = Duration::from_secs(30);
pub const WORK_PLACEMENT_STALL_INTERVAL: Duration = Duration::from_secs(5);

/// Adaptive board poll cadence matching the Swift desktop app.
pub fn board_poll_interval(level: PressureLevel, window_active: bool) -> Duration {
    if !window_active {
        return INACTIVE_BOARD_POLL_INTERVAL;
    }
    match level {
        PressureLevel::Critical => Duration::from_secs(6),
        PressureLevel::Red => Duration::from_secs(11),
        PressureLevel::Warning => Duration::from_secs(18),
        PressureLevel::Normal | PressureLevel::Unknown => Duration::from_secs(30),
    }
}

/// Work Queue focus cadence: near-live while active work is running or queued,
/// slower when idle, and paused when the window is inactive.
pub fn work_focus_interval(queue_depth: usize, lease_count: usize, window_active: bool) -> Duration {
    if !window_active {
        return WORK_FOCUS_INACTIVE_INTERVAL;
    }
    if queue_depth > 0 || lease_count > 0 {
        WORK_FOCUS_BUSY_INTERVAL
    } else {
        WORK_FOCUS_IDLE_INTERVAL
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BoardRequestPlan {
    pub full_status: bool,
    pub includes: Vec<&'static str>,
}

/// Computes the smallest `session-pressure board` request that keeps the active
/// pane truthful without paying for inactive panes or calm-host `--full` reads.
pub fn plan_board_request(
    section: Section,
    window_active: bool,
    board: &PressureBoard,
    full_status_age: Option<Duration>,
) -> BoardRequestPlan {
    if !window_active {
        return BoardRequestPlan {
            full_status: false,
            includes: Vec::new(),
        };
    }

    let wants_full = matches!(section, Section::Overview | Section::Trees | Section::Monitor);
    let full_stale = full_status_age.map_or(true, |age| age > FULL_STATUS_MAX_AGE);
    let missing_trees = board.snapshot.agent_tree_count > 0 && board.snapshot.top_agent_trees.is_empty();
    let full_status = wants_full && (full_stale || missing_trees || board.coverage.is_none());

    let mut includes = Vec::new();
    if matches!(section, Section::Overview | Section::Monitor) && (board.doctor.is_none() || full_stale) {
        includes.push("doctor");
    }
    if matches!(section, Section::Overview | Section::Work | Section::Telemetry) {
        includes.push("calibration");
    }
    if board.policy.is_none() || matches!(section, Section::Policy) {
        includes.push("policy");
    }
    if board.launchd.is_none()
        || matches!(section, Section::Monitor)
        || (board.coverage.is_none() && wants_full && full_stale)
    {
        includes.push("monitor");
    }
    if matches!(section, Section::Storage) {
        includes.push("idle");
    }
    if matches!(section, Section::Telemetry) {
        includes.push("telemetry");
    }

    BoardRequestPlan {
        full_status,
        includes,
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct WorkAuxPlan {
    pub fetch_headroom: bool,
    pub fetch_placement: bool,
}

/// Decides which secondary Work Queue reads (`work headroom`, SSH-backed
/// `work placement`) are due. Never runs off the Work pane or while inactive.
pub fn plan_work_aux_reads(
    section: Section,
    window_active: bool,
    is_resource_admission: Option<bool>,
    has_headroom: bool,
    headroom_age: Option<Duration>,
    has_active_stall: bool,
    placement_age: Option<Duration>,
) -> WorkAuxPlan {
    if !window_active || section != Section::Work {
        return WorkAuxPlan {
            fetch_headroom: false,
            fetch_placement: false,
        };
    }

    let wants_headroom = is_resource_admission != Some(false)
        && (!has_headroom || headroom_age.map_or(true, |age| age >= WORK_HEADROOM_MIN_INTERVAL));
    let placement_interval = if has_active_stall {
        WORK_PLACEMENT_STALL_INTERVAL
    } else {
        WORK_PLACEMENT_NORMAL_INTERVAL
    };
    let wants_placement = placement_age.map_or(true, |age| age >= placement_interval);

    WorkAuxPlan {
        fetch_headroom: wants_headroom,
        fetch_placement: wants_placement,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::models::{CoverageReport, DoctorEnvelope, LaunchdStatus, PressurePolicy};

    #[test]
    fn board_cadence_scales_with_pressure_and_backs_off_when_inactive() {
        assert_eq!(board_poll_interval(PressureLevel::Normal, true), Duration::from_secs(30));
        assert_eq!(board_poll_interval(PressureLevel::Warning, true), Duration::from_secs(18));
        assert_eq!(board_poll_interval(PressureLevel::Red, true), Duration::from_secs(11));
        assert_eq!(board_poll_interval(PressureLevel::Critical, true), Duration::from_secs(6));
        assert_eq!(board_poll_interval(PressureLevel::Critical, false), Duration::from_secs(60));
    }

    #[test]
    fn work_focus_cadence_respects_activity_and_window_focus() {
        assert_eq!(work_focus_interval(1, 0, true), WORK_FOCUS_BUSY_INTERVAL);
        assert_eq!(work_focus_interval(0, 1, true), WORK_FOCUS_BUSY_INTERVAL);
        assert_eq!(work_focus_interval(0, 0, true), WORK_FOCUS_IDLE_INTERVAL);
        assert_eq!(work_focus_interval(3, 2, false), WORK_FOCUS_INACTIVE_INTERVAL);
    }

    #[test]
    fn board_plan_is_light_when_inactive_and_stays_compact_on_calm_host() {
        let mut board = PressureBoard::default();
        board.coverage = Some(CoverageReport::default());
        board.policy = Some(PressurePolicy::default());
        board.launchd = Some(LaunchdStatus::default());
        board.doctor = Some(DoctorEnvelope::default());
        board.snapshot.agent_tree_count = 0;

        let inactive = plan_board_request(Section::Overview, false, &board, None);
        assert!(!inactive.full_status);
        assert!(inactive.includes.is_empty());

        let calm = plan_board_request(Section::Overview, true, &board, Some(Duration::from_secs(30)));
        assert!(!calm.full_status);
        assert_eq!(calm.includes, vec!["calibration"]);

        board.snapshot.agent_tree_count = 2;
        let missing_trees = plan_board_request(Section::Overview, true, &board, Some(Duration::from_secs(30)));
        assert!(missing_trees.full_status);

        board.snapshot.agent_tree_count = 0;
        let stale = plan_board_request(Section::Overview, true, &board, Some(Duration::from_secs(95)));
        assert!(stale.full_status);
        assert!(stale.includes.contains(&"doctor"));

        let storage = plan_board_request(Section::Storage, true, &board, Some(Duration::from_secs(30)));
        assert!(!storage.full_status);
        assert_eq!(storage.includes, vec!["idle"]);

        let telemetry = plan_board_request(Section::Telemetry, true, &board, Some(Duration::from_secs(30)));
        assert!(!telemetry.full_status);
        assert_eq!(telemetry.includes, vec!["calibration", "telemetry"]);
    }

    #[test]
    fn work_aux_reads_only_run_on_active_work_pane_and_respect_throttles() {
        let off_pane = plan_work_aux_reads(Section::Overview, true, Some(true), false, None, false, None);
        assert_eq!(off_pane, WorkAuxPlan { fetch_headroom: false, fetch_placement: false });

        let inactive = plan_work_aux_reads(Section::Work, false, Some(true), false, None, true, None);
        assert_eq!(inactive, WorkAuxPlan { fetch_headroom: false, fetch_placement: false });

        let fresh = plan_work_aux_reads(
            Section::Work,
            true,
            Some(true),
            true,
            Some(Duration::from_secs(4)),
            false,
            Some(Duration::from_secs(10)),
        );
        assert_eq!(fresh, WorkAuxPlan { fetch_headroom: false, fetch_placement: false });

        let stalled = plan_work_aux_reads(
            Section::Work,
            true,
            Some(false),
            true,
            Some(Duration::from_secs(20)),
            true,
            Some(Duration::from_secs(6)),
        );
        assert_eq!(stalled, WorkAuxPlan { fetch_headroom: false, fetch_placement: true });
    }
}
