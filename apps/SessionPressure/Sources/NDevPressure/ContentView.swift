import AppKit
import SwiftUI
import NDevPressureCore

/// Main window limits. The scene gate in the tests derives the narrowest
/// detail pane from these, so a page that cannot fit it fails `swift test`.
enum WindowLayout {
    static let minWidth: CGFloat = 980
    static let minHeight: CGFloat = 640
    static let sidebarMinWidth: CGFloat = 200
    static let sidebarIdealWidth: CGFloat = 220
    static let sidebarMaxWidth: CGFloat = 280
    /// The detail pane in the narrowest window with the widest sidebar.
    static var narrowestDetailWidth: CGFloat { minWidth - sidebarMaxWidth }
}

struct ContentView: View {
    @EnvironmentObject private var store: PressureStore
    @Environment(\.scenePhase) private var scenePhase
    @StateObject private var hetzner = HetznerStore()
    @StateObject private var capacity = RunnerCapacityStore()
    @State private var windowVisible = true
    @State private var selectedSettingsSection: SettingsSection = .general
    @AppStorage(AppPreferenceKey.showDayGate) private var showDayGate = true
    @AppStorage(AppPreferenceKey.showHetzner) private var showHetzner = true

    private func visibleSection(_ section: PressureStore.Section) -> Bool {
        switch section {
        case .dayGate: showDayGate
        case .hetzner: showHetzner
        default: true
        }
    }

    var body: some View {
        NavigationSplitView {
            sidebar
                .navigationSplitViewColumnWidth(min: WindowLayout.sidebarMinWidth, ideal: WindowLayout.sidebarIdealWidth, max: WindowLayout.sidebarMaxWidth)
        } detail: {
            detail
        }
        .frame(minWidth: WindowLayout.minWidth, minHeight: WindowLayout.minHeight)
        .toolbar { toolbar }
        .task { store.start() }
        .onAppear {
            windowVisible = true
            store.setWindowOpen(true)
            updateHetznerPolling()
        }
        .onDisappear {
            // Do NOT stop the store here. The app deliberately outlives its
            // window to serve the menu-bar extra, and stopping the poll left
            // that gauge and the dock badge frozen at whatever the pressure
            // happened to be when the window closed.
            windowVisible = false
            hetzner.trimTransientCaches()
            capacity.trimTransientCaches()
            store.setWindowOpen(false)
        }
        .onChange(of: scenePhase, initial: true) { _, phase in
            store.setApplicationActive(phase == .active)
            updateHetznerPolling()
        }
        .onChange(of: store.selectedSection) { _, _ in updateHetznerPolling() }
        .onOpenURL { store.handleDeepLink($0) }
        .onAppear { capacity.onReport = { [weak watch = store.runnerWatch] in watch?.ingest($0) } }
        .onChange(of: store.capacityFocusRequest) { _, request in
            guard let request else { return }
            capacity.focus(alertID: request.capacityAlertID, host: request.host)
            Task { await hetzner.selectHost(request.host) }
            store.capacityFocusRequest = nil
        }
        .background(
            MainWindowObserver { visible in
                guard windowVisible != visible else { return }
                windowVisible = visible
                store.setWindowVisible(visible)
                if !visible {
                    hetzner.stop()
                    capacity.setPaneActive(false)
                } else {
                    updateHetznerPolling()
                }
            }
        )
    }

    private var sidebar: some View {
        VStack(spacing: 0) {
            HStack(spacing: 10) {
                LevelBadge(level: store.board.level, compact: true)
                VStack(alignment: .leading, spacing: 2) {
                    Text("NDev Pressure")
                        .font(.headline)
                    Text(store.board.policy?.modeLabel ?? "—")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
                Spacer()
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 12)

            Divider()

            List(selection: $store.selectedSection) {
                ForEach(PressureStore.Section.allCases.filter { visibleSection($0) }) { section in
                    Label {
                        HStack {
                            Text(section.rawValue)
                            Spacer()
                            Text(section.shortcutLabel)
                                .font(.caption.monospaced())
                                .foregroundStyle(.tertiary)
                        }
                    } icon: {
                        Image(systemName: section.systemImage)
                    }
                    .tag(section)
                    .help(PressureHelp.section(section.rawValue) + " \(section.shortcutLabel). Remap in System Settings → Keyboard → App Shortcuts using this menu title.")
                }
            }
            .listStyle(.sidebar)

            Divider()

            VStack(alignment: .leading, spacing: 6) {
                HStack(spacing: 6) {
                    Circle()
                        .fill(store.isRefreshing ? PressureTheme.levelColor(.warning) : PressureTheme.levelColor(.normal))
                        .frame(width: 7, height: 7)
                    Text(store.isRefreshing ? "Refreshing…" : store.lastError == nil ? "Polling" : "Read failed")
                        .font(.caption)
                    Spacer()
                    if store.isRefreshing {
                        ProgressView().controlSize(.mini)
                    }
                }
                .help(store.isRefreshing
                    ? "Refreshing ndev session pressure contracts…"
                    : store.workFocusPollActive
                        ? "Full board adaptive poll plus Work Queue focus poll (~2.5s work status)."
                        : store.diskFocusPollActive
                            ? "Compact board poll plus one bounded live disk-write sample every 15 seconds."
                            : "Adaptive poll active. Interval shortens under warning/red/critical.")
                Text(summaryLine)
                    .font(PressureTheme.monoCaption)
                    .foregroundStyle(.secondary)
                    .lineLimit(2)
                    .help("Compact free memory · host CPU · agent tree count from the latest board.")
            }
            .padding(12)
            .help(store.binaryPath.isEmpty ? PressureHelp.binaryPath : "Using \(store.binaryPath)")
        }
        .background(.thinMaterial)
    }

    @ViewBuilder
    private var detail: some View {
        switch store.selectedSection {
        case .overview: OverviewView()
        case .dayGate: DayGateView()
        case .trees: TreesView()
        case .processIncidents: ProcessIncidentsView()
        case .diskWrites: DiskWritesView()
        case .storage: StorageView()
        case .work: WorkView()
        case .hetzner: HetznerView(hetzner: hetzner, capacity: capacity)
        case .policy: PolicyView()
        case .monitor: MonitorView()
        case .telemetry: TelemetryView()
        case .settings: AppSettingsView(selected: $selectedSettingsSection)
                .navigationTitle("Settings")
        }
    }

    @ToolbarContentBuilder
    private var toolbar: some ToolbarContent {
        // Back sits on the leading edge (left) where macOS puts navigation — not
        // buried in the trailing group next to the bell. It reserves its 28×28
        // slot always (opacity 0 at root) so appearing never nudges the trailing items.
        ToolbarItem(placement: .navigation) {
            BackButton()
                .environmentObject(store)
        }

        ToolbarItemGroup(placement: .primaryAction) {
            NotificationBell()
                .environmentObject(store)

            if let at = store.selectedSection == .hetzner ? hetzner.ledgerCheckedAt : store.selectedSectionRefreshedAt {
                Button {
                    Task {
                        if store.selectedSection == .hetzner { async let capacityRead: Void = capacity.refresh(); await hetzner.refreshNow(); await capacityRead }
                        else { await store.refresh(live: false, light: false) }
                    }
                } label: {
                    ReadAgeView(date: at)
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(.secondary)
                }
                .buttonStyle(.plain)
                .help("Time since this section was read successfully — click to refresh now. Using \(store.binaryPath)")
            } else {
                Text("No successful read").font(.caption).foregroundStyle(.secondary)
            }
            if let message = store.statusMessage ?? store.busyAction {
                Text(message)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            if let error = store.lastError {
                // Unconfirmed actions (Run now, Run all) fail silently otherwise:
                // a waiter can leave the queue between a 2.5s poll and the click,
                // and an icon-only glyph is not a report of that.
                Button {
                    store.lastError = nil
                } label: {
                    Label(error, systemImage: "exclamationmark.triangle.fill")
                        .lineLimit(1)
                        .truncationMode(.middle)
                        .foregroundStyle(PressureTheme.levelColor(.warning))
                }
                .frame(maxWidth: 420)
                .help("\(error)\n\nClick to dismiss.")
            }
            Button {
                Task {
                    if store.selectedSection == .hetzner { async let capacityRead: Void = capacity.refresh(); await hetzner.refreshNow(); await capacityRead }
                    else { await store.refresh(live: false, light: false) }
                }
            } label: {
                Label("Refresh", systemImage: "arrow.clockwise")
                    .labelStyle(.iconOnly)
                    .font(.system(size: 13, weight: .medium))
            }
            .buttonStyle(.plain)
            .disabled(store.selectedSection == .hetzner ? hetzner.refreshing : store.isRefreshing)
            .keyboardShortcut("r", modifiers: [.command])
            .help(PressureHelp.refresh + " (⌘R)")

            if store.selectedSection != .hetzner {
            Button {
                Task { await store.refresh(live: true, light: false) }
            } label: {
                Label("Live sample", systemImage: "bolt.horizontal.circle")
                    .labelStyle(.iconOnly)
                    .font(.system(size: 13, weight: .medium))
            }
            .buttonStyle(.plain)
            .disabled(store.isRefreshing)
            .keyboardShortcut("r", modifiers: [.command, .shift])
            .help(PressureHelp.liveSample + " (⌘⇧R)")
            }

            // Help sits farthest right — not buried next to the bell.
            Button {
                selectedSettingsSection = .about
                store.selectedSection = .settings
            } label: {
                Image(systemName: "questionmark.circle")
                    .font(.system(size: 15, weight: .regular))
            }
            .buttonStyle(.plain)
            .help("About & Help — guide, wiki and search (inside Settings)")
            .accessibilityLabel("About and Help")
            .accessibilityHint("Open help inside Settings")
        }
    }

    private func updateHetznerPolling() {
        let active = scenePhase == .active && windowVisible && store.selectedSection == .hetzner
        if active { hetzner.start() } else { hetzner.stop() }
        capacity.setPaneActive(active)
    }

    private var summaryLine: String {
        let s = store.board.snapshot
        return "free \(s.freePercent)% · cpu \(Int(s.hostCPUPercent.rounded()))% · \(s.agentTreeCount) trees"
    }
}

/// Observes miniaturize and occlusion changes for the hosting main NSWindow only,
/// ignoring unrelated windows (such as Settings) and remaining a no-op inside
/// windowless NSHostingView scene renders.
private struct MainWindowObserver: NSViewRepresentable {
    var onVisibilityChange: (Bool) -> Void

    func makeCoordinator() -> Coordinator {
        Coordinator(onVisibilityChange: onVisibilityChange)
    }

    func makeNSView(context: Context) -> ObservingView {
        let view = ObservingView()
        view.onWindowChange = { [weak coordinator = context.coordinator] window in
            coordinator?.attach(to: window)
        }
        return view
    }

    func updateNSView(_ nsView: ObservingView, context: Context) {
        context.coordinator.onVisibilityChange = onVisibilityChange
        context.coordinator.attach(to: nsView.window)
    }

    static func dismantleNSView(_ nsView: ObservingView, coordinator: Coordinator) {
        coordinator.detach()
    }

    final class ObservingView: NSView {
        var onWindowChange: ((NSWindow?) -> Void)?

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            onWindowChange?(window)
        }
    }

    @MainActor
    final class Coordinator {
        var onVisibilityChange: (Bool) -> Void
        private weak var observedWindow: NSWindow?
        private var tokens: [NSObjectProtocol] = []

        init(onVisibilityChange: @escaping (Bool) -> Void) {
            self.onVisibilityChange = onVisibilityChange
        }

        func attach(to window: NSWindow?) {
            guard window !== observedWindow else { return }
            detach()
            guard let window else { return }
            observedWindow = window
            let center = NotificationCenter.default
            let names: [Notification.Name] = [
                NSWindow.didMiniaturizeNotification,
                NSWindow.didDeminiaturizeNotification,
                NSWindow.didChangeOcclusionStateNotification,
            ]
            for name in names {
                let token = center.addObserver(forName: name, object: window, queue: .main) { [weak self, weak window] _ in
                    MainActor.assumeIsolated {
                        guard let self, let window else { return }
                        self.report(window: window)
                    }
                }
                tokens.append(token)
            }
            if window.isVisible {
                report(window: window)
            }
        }

        func detach() {
            for token in tokens {
                NotificationCenter.default.removeObserver(token)
            }
            tokens.removeAll()
            observedWindow = nil
        }

        private func report(window: NSWindow) {
            let visible = !window.isMiniaturized && window.occlusionState.contains(.visible)
            onVisibilityChange(visible)
        }
    }
}
