import Foundation

public enum PressureFormat {
    public static func mb(_ value: Double) -> String {
        if value >= 1024 {
            let gib = value / 1024
            return String(format: gib == gib.rounded() ? "%.0f GiB" : "%.1f GiB", gib)
        }
        return String(format: value == value.rounded() ? "%.0f MiB" : "%.1f MiB", value)
    }

    public static func percent(_ value: Double) -> String {
        if value == value.rounded() {
            return String(format: "%.0f%%", value)
        }
        return String(format: "%.1f%%", value)
    }

    /// Swap-out throughput, e.g. "4.1 MB/s"; nil before two counter reads.
    public static func swapOutRate(_ value: Double?) -> String {
        guard let value else { return "—" }
        return String(format: "%.1f MB/s", value)
    }

    public static func percentInt(_ value: Int) -> String {
        "\(value)%"
    }

    public static func duration(seconds: Int64?) -> String {
        guard let seconds, seconds >= 0 else { return "—" }
        let s = Int(seconds)
        if s < 60 { return "\(s)s" }
        if s < 3600 { return "\(s / 60)m" }
        if s < 86_400 {
            let h = s / 3600
            let m = (s % 3600) / 60
            return m == 0 ? "\(h)h" : "\(h)h \(m)m"
        }
        let d = s / 86_400
        let h = (s % 86_400) / 3600
        return h == 0 ? "\(d)d" : "\(d)d \(h)h"
    }

    public static func durationMS(_ milliseconds: Int64) -> String {
        if milliseconds < 1_000 { return "\(milliseconds)ms" }
        return duration(seconds: milliseconds / 1_000)
    }

    public static func relative(_ date: Date?, relativeTo now: Date = Date()) -> String {
        guard let date else { return "—" }
        let dict = Thread.current.threadDictionary
        let formatter: RelativeDateTimeFormatter
        if let cached = dict["NDevPressure.RelativeDateTimeFormatter.abbreviated"] as? RelativeDateTimeFormatter {
            formatter = cached
        } else {
            let f = RelativeDateTimeFormatter()
            f.unitsStyle = .abbreviated
            dict["NDevPressure.RelativeDateTimeFormatter.abbreviated"] = f
            formatter = f
        }
        return formatter.localizedString(for: date, relativeTo: now)
    }

    public static func shortTime(_ date: Date?) -> String {
        guard let date else { return "—" }
        return date.formatted(date: .omitted, time: .shortened)
    }

    public static func bytes(_ value: Int64?) -> String {
        guard let value else { return "—" }
        if value < 1024 { return "\(value) B" }
        if value < 1024 * 1024 {
            return String(format: "%.1f KiB", Double(value) / 1024)
        }
        if value < 1024 * 1024 * 1024 {
            return String(format: "%.2f MiB", Double(value) / (1024 * 1024))
        }
        return String(format: "%.1f GiB", Double(value) / (1024 * 1024 * 1024))
    }

    public static func pid(_ value: Int?) -> String {
        guard let value, value > 0 else { return "—" }
        return String(value)
    }

    public static func shortSession(_ id: String?) -> String {
        guard let id, !id.isEmpty else { return "—" }
        if id.count <= 12 { return id }
        return String(id.prefix(8)) + "…"
    }

    public static func agentLabel(_ agent: String) -> String {
        agent.isEmpty ? "agent" : agent
    }

    /// Adaptive UI poll interval mirroring resident cadence philosophy.
    /// Tuned lower for idle CPU — spikes only matter at red/critical.
    public static func pollInterval(for level: PressureLevel, profile: RefreshProfile = .default) -> TimeInterval {
        let base: TimeInterval
        switch level {
        case .critical: base = 6
        case .red: base = 11
        case .warning: base = 18
        case .normal, .unknown: base = 30
        }
        return profile.scaled(base)
    }

    /// Disk Writes pane: one bounded live sample per interval while visible.
    public static let diskFocusPollInterval: TimeInterval = 30

    /// Idle/visibility backoff — app sleeps 60s when never visible
    public static let boardIdleBackoffInterval: TimeInterval = 60

    /// History freshness threshold for diskWrites — 600s halves IO vs 300s.
    public static let diskHistoryFreshInterval: TimeInterval = 600

    /// Cadence while the main window is closed. The menu-bar extra outlives the
    /// window by design, so its gauge must keep moving — but nothing else is on
    /// screen, so this is deliberately far slower than the windowed ladder.
    public static let menuBarOnlyPollInterval: TimeInterval = 60

    public static let workFocusBusyPollInterval: TimeInterval = 4.5
    public static let workFocusIdlePollInterval: TimeInterval = 18
    public static let workFocusSuspendedCheckInterval: TimeInterval = 45

    /// Work Queue focus cadence: near-live for active work, lower churn when
    /// empty, and no CLI refresh while the interface is inactive.
    public static func workFocusPollInterval(
        queueDepth: Int,
        leaseCount: Int,
        interfaceActive: Bool,
        profile: RefreshProfile = .default
    ) -> TimeInterval {
        guard interfaceActive else { return workFocusSuspendedCheckInterval }
        if queueDepth > 0 || leaseCount > 0 { return profile.scaled(workFocusBusyPollInterval) }
        return profile.scaled(workFocusIdlePollInterval)
    }

    /// One-line summary of every effective cadence for a profile, shown in
    /// Settings so the operator sees what a choice really does.
    public static func cadenceSummary(_ profile: RefreshProfile) -> String {
        func s(_ t: TimeInterval) -> String {
            t == t.rounded() ? "\(Int(t)) s" : String(format: "%.1f s", t)
        }
        return "Normal \(s(pollInterval(for: .normal, profile: profile))) · Warning \(s(pollInterval(for: .warning, profile: profile))) · Red \(s(pollInterval(for: .red, profile: profile))) · Critical \(s(pollInterval(for: .critical, profile: profile)))\n"
            + "Menu bar only \(s(profile.scaled(menuBarOnlyPollInterval))) · Work Queue \(s(profile.scaled(workFocusBusyPollInterval)))/\(s(profile.scaled(workFocusIdlePollInterval))) · Disk Writes \(s(profile.scaled(diskFocusPollInterval)))"
    }

    public static func shortOperationID(_ id: String?) -> String {
        guard let id, !id.isEmpty else { return "—" }
        if id.count <= 12 { return id }
        return String(id.prefix(8)) + "…"
    }

    public static func shortDigest(_ digest: String?) -> String {
        guard let digest, !digest.isEmpty else { return "—" }
        if digest.hasPrefix("sha256:"), digest.count > 19 {
            return "sha256:" + String(digest.dropFirst(7).prefix(8)) + "…"
        }
        if digest.count <= 16 { return digest }
        return String(digest.prefix(12)) + "…"
    }
}
