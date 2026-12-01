//! Control-plane client for Session Pressure. The UI never samples the host.

pub mod client;
pub mod commands;
pub mod format;
pub mod models;
pub mod polling;

pub use client::{ClientError, PressureClient};
pub use commands::{Command, CommandKind, commands, filter_commands};
pub use format::{
    bytes, duration_ms, mb, percent, rate_bps, relative_hint, short_id, swap_out_rate,
};
pub use models::*;
pub use polling::{
    BoardRequestPlan, FULL_STATUS_MAX_AGE, INACTIVE_BOARD_POLL_INTERVAL, WORK_FOCUS_BUSY_INTERVAL,
    WORK_FOCUS_IDLE_INTERVAL, WORK_FOCUS_INACTIVE_INTERVAL, WORK_HEADROOM_MIN_INTERVAL,
    WORK_PLACEMENT_NORMAL_INTERVAL, WORK_PLACEMENT_STALL_INTERVAL, WorkAuxPlan,
    board_poll_interval, plan_board_request, plan_work_aux_reads, work_focus_interval,
};
