import SwiftUI
import NDevPressureCore

/// A read age needs human-scale freshness, not a per-second layout timer.
struct ReadAgeView: View {
    let date: Date

    var body: some View {
        TimelineView(.periodic(from: .now, by: 15)) { context in
            Text(Self.label(date: date, now: context.date))
        }
    }

    private static func label(date: Date, now: Date) -> String {
        if now.timeIntervalSince(date) < 1 { return "just now" }
        return PressureFormat.relative(date, relativeTo: now)
    }
}
