import Cocoa
import SwiftUI
import AVFoundation

struct BridgeStatus: Codable {
    var running: Bool = false
    var serial_online: Bool = false
    var radio_powered_on: Bool = false
    var freq_hz: UInt64 = 0
    var model: String = "IC-7300MK2"
    var tx_enabled: Bool = false
    var radio_in_tx: Bool = false
    var spectrum_mode: String = "reassemble"
    var spectrum_interp_fps: Int = 30
    var client_connected: Bool = false
    var client_name: String = ""
    var client_ip: String = ""
    var raw_fps: Double = 0
    var out_fps: Double = 0
    var rx_peak: Int32 = 0
    var tx_peak: Int32 = 0
}

struct ProbeResult: Codable {
    var powered_on: Bool
    var freq_hz: UInt64
}

enum RadioPowerState: Equatable {
    case unknown
    case off
    case poweringOn
    case on
    case poweringOff
}

@MainActor
final class BridgeController: ObservableObject {
    @Published var isRunning: Bool = false
    @Published var isStopping: Bool = false
    @Published var radioPower: RadioPowerState = .unknown
    @Published var freqHz: UInt64 = 0
    @Published var status: BridgeStatus = BridgeStatus()
    @Published var micAuthorized: Bool = true
    @Published var confirmPowerOff: Bool = false
    @Published var toastText: String = ""
    @Published var logLines: [String] = []
    @Published var configPath: String

    private let adminPort: Int = 50010
    private var process: Process?
    private var outputPipe: Pipe?
    private var pollTimer: Timer?
    private var logFileHandle: FileHandle?
    private var logFilePath: String = ""
    private var logWrittenBytes: UInt64 = 0
    private let maxLogFileBytes: UInt64 = 2 * 1024 * 1024 // 2 MB per file (keeps 1 rotated backup = <=4 MB total)
    private let maxLogLines = 300

    var binaryPath: String {
        if let bundleExec = Bundle.main.executableURL {
            let sibling = bundleExec.deletingLastPathComponent().appendingPathComponent("icom-lan-bridge").path
            if FileManager.default.isExecutableFile(atPath: sibling) {
                return sibling
            }
        }
        return (NSHomeDirectory() as NSString).appendingPathComponent("icom-lan-bridge/icom-lan-bridge")
    }

    var formattedFreq: String {
        guard freqHz > 0 else { return "" }
        let mhz = freqHz / 1_000_000
        let khz = (freqHz % 1_000_000) / 1_000
        let hz  = freqHz % 1_000
        return String(format: "%d.%03d.%03d MHz", mhz, khz, hz)
    }

    init() {
        let envCfg = ProcessInfo.processInfo.environment["ICOM_BRIDGE_CONFIG"] ?? ""
        let appDirCfg = Bundle.main.bundleURL.deletingLastPathComponent().appendingPathComponent("config.json").path
        let defaultCfg = (NSHomeDirectory() as NSString).appendingPathComponent("icom-lan-bridge/config.json")

        if !envCfg.isEmpty && FileManager.default.fileExists(atPath: envCfg) {
            self.configPath = envCfg
        } else if FileManager.default.fileExists(atPath: appDirCfg) {
            self.configPath = appDirCfg
        } else {
            self.configPath = defaultCfg
        }

        checkAndRequestMicrophone()
        appendLog("IcomLanBridge 已就绪")
        appendLog("配置文件: \(configPath)")
        probeRadioState()
    }

    func checkAndRequestMicrophone() {
        switch AVCaptureDevice.authorizationStatus(for: .audio) {
        case .authorized:
            micAuthorized = true
        case .notDetermined:
            micAuthorized = false
            AVCaptureDevice.requestAccess(for: .audio) { [weak self] granted in
                DispatchQueue.main.async {
                    self?.micAuthorized = granted
                    self?.appendLog(granted ? "已获得系统麦克风权限" : "警告: 未获得麦克风权限，接收音频将静音")
                }
            }
        default:
            micAuthorized = false
            appendLog("警告: 麦克风权限被拒绝，请在系统设置 -> 隐私与安全性 -> 麦克风 中允许 IcomLanBridge")
        }
    }

    func openMicrophoneSettings() {
        if let url = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone") {
            NSWorkspace.shared.open(url)
        }
    }

    func openConfigFile() {
        let url = URL(fileURLWithPath: configPath)
        if FileManager.default.fileExists(atPath: configPath) {
            NSWorkspace.shared.open(url)
        } else {
            showToast("未找到配置文件")
            appendLog("错误: 配置文件不存在 \(configPath)")
        }
    }

    func clearLogs() {
        logLines.removeAll()
    }

    private func showToast(_ msg: String) {
        toastText = msg
        DispatchQueue.main.asyncAfter(deadline: .now() + 3.0) { [weak self] in
            if self?.toastText == msg {
                self?.toastText = ""
            }
        }
    }

    private func appendLog(_ line: String) {
        let trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        logLines.append(trimmed)
        if logLines.count > maxLogLines {
            logLines.removeFirst(logLines.count - maxLogLines)
        }
        if let data = (trimmed + "\n").data(using: .utf8) {
            if logFileHandle != nil {
                if logWrittenBytes + UInt64(data.count) > maxLogFileBytes {
                    rotateLogFile()
                }
                logFileHandle?.write(data)
                logWrittenBytes += UInt64(data.count)
            }
        }
    }

    private func openLogFile() {
        let path = URL(fileURLWithPath: configPath).deletingLastPathComponent().appendingPathComponent("bridge.log").path
        logFilePath = path
        if let attrs = try? FileManager.default.attributesOfItem(atPath: path),
           let sz = attrs[.size] as? UInt64, sz > maxLogFileBytes {
            rotateLogFile()
            return
        }
        if !FileManager.default.fileExists(atPath: path) {
            FileManager.default.createFile(atPath: path, contents: nil)
        }
        logFileHandle?.closeFile()
        logFileHandle = FileHandle(forWritingAtPath: path)
        logWrittenBytes = logFileHandle?.seekToEndOfFile() ?? 0
    }

    private func rotateLogFile() {
        guard !logFilePath.isEmpty else { return }
        logFileHandle?.closeFile()
        logFileHandle = nil
        let backup = logFilePath + ".1"
        let fm = FileManager.default
        if fm.fileExists(atPath: backup) {
            try? fm.removeItem(atPath: backup)
        }
        if fm.fileExists(atPath: logFilePath) {
            try? fm.moveItem(atPath: logFilePath, toPath: backup)
        }
        fm.createFile(atPath: logFilePath, contents: nil)
        logFileHandle = FileHandle(forWritingAtPath: logFilePath)
        logWrittenBytes = 0
    }

    // One-shot read-only probe when service is stopped.
    func probeRadioState() {
        guard !isRunning else {
            pollStatus()
            return
        }
        guard radioPower != .poweringOn && radioPower != .poweringOff else { return }
        guard FileManager.default.isExecutableFile(atPath: binaryPath),
              FileManager.default.fileExists(atPath: configPath) else {
            return
        }

        let bin = binaryPath
        let cfg = configPath
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            let proc = Process()
            proc.executableURL = URL(fileURLWithPath: bin)
            proc.arguments = ["-config", cfg, "-probe-radio"]
            let pipe = Pipe()
            proc.standardOutput = pipe
            proc.standardError = Pipe()
            do {
                try proc.run()
                proc.waitUntilExit()
                let data = pipe.fileHandleForReading.readDataToEndOfFile()
                let decoded = try? JSONDecoder().decode(ProbeResult.self, from: data)
                DispatchQueue.main.async {
                    guard let self = self, !self.isRunning,
                          self.radioPower != .poweringOn, self.radioPower != .poweringOff else { return }
                    if let res = decoded {
                        self.radioPower = res.powered_on ? .on : .off
                        self.freqHz = res.freq_hz
                    } else {
                        self.radioPower = .unknown
                    }
                }
            } catch {
                DispatchQueue.main.async {
                    self?.radioPower = .unknown
                }
            }
        }
    }

    func toggleService() {
        if isRunning {
            stopService()
        } else {
            startService()
        }
    }

    func startService() {
        guard !isRunning && !isStopping else { return }
        guard FileManager.default.isExecutableFile(atPath: binaryPath) else {
            showToast("缺少核心程序 icom-lan-bridge")
            appendLog("错误: 未找到可执行文件 \(binaryPath)")
            return
        }
        guard FileManager.default.fileExists(atPath: configPath) else {
            showToast("未找到 config.json")
            appendLog("错误: 配置文件不存在 \(configPath)")
            return
        }

        openLogFile()

        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: binaryPath)
        proc.arguments = [
            "-config", configPath,
            "-admin-addr", "127.0.0.1:\(adminPort)"
        ]

        let pipe = Pipe()
        proc.standardOutput = pipe
        proc.standardError = pipe

        pipe.fileHandleForReading.readabilityHandler = { [weak self] fh in
            let data = fh.availableData
            if data.isEmpty { return }
            if let text = String(data: data, encoding: .utf8) {
                let parts = text.components(separatedBy: .newlines)
                DispatchQueue.main.async {
                    for p in parts where !p.isEmpty {
                        self?.appendLog(p)
                    }
                }
            }
        }

        proc.terminationHandler = { [weak self] p in
            pipe.fileHandleForReading.readabilityHandler = nil
            DispatchQueue.main.async {
                self?.pollTimer?.invalidate()
                self?.pollTimer = nil
                self?.process = nil
                self?.outputPipe = nil
                self?.isRunning = false
                self?.isStopping = false
                self?.status = BridgeStatus()
                self?.appendLog("桥接服务已停止 (code=\(p.terminationStatus))")
            }
        }

        do {
            try proc.run()
            self.process = proc
            self.outputPipe = pipe
            self.isRunning = true
            self.isStopping = false
            appendLog("桥接服务已启动 (PID=\(proc.processIdentifier))")
            startPolling()
        } catch {
            showToast("启动失败")
            appendLog("启动失败: \(error.localizedDescription)")
        }
    }

    func stopService() {
        pollTimer?.invalidate()
        pollTimer = nil

        guard let proc = process, proc.isRunning else {
            isRunning = false
            isStopping = false
            status = BridgeStatus()
            return
        }

        isStopping = true
        appendLog("正在停止桥接服务...")
        proc.terminate()

        DispatchQueue.global().asyncAfter(deadline: .now() + 2.5) {
            if proc.isRunning {
                kill(proc.processIdentifier, SIGKILL)
            }
        }
    }

    func stopServiceSynchronouslyForQuit() {
        pollTimer?.invalidate()
        pollTimer = nil
        guard let proc = process, proc.isRunning else { return }
        proc.terminate()
        let deadline = Date().addingTimeInterval(2.0)
        while proc.isRunning && Date() < deadline {
            Thread.sleep(forTimeInterval: 0.05)
        }
        if proc.isRunning {
            kill(proc.processIdentifier, SIGKILL)
        }
    }

    private func startPolling() {
        pollTimer?.invalidate()
        pollTimer = Timer.scheduledTimer(withTimeInterval: 1.0, repeats: true) { [weak self] _ in
            Task { @MainActor in
                self?.pollStatus()
            }
        }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { [weak self] in
            self?.pollStatus()
        }
    }

    private func pollStatus() {
        guard isRunning, let url = URL(string: "http://127.0.0.1:\(adminPort)/status") else { return }
        var req = URLRequest(url: url)
        req.timeoutInterval = 0.8
        URLSession.shared.dataTask(with: req) { [weak self] data, _, err in
            guard err == nil, let data = data,
                  let decoded = try? JSONDecoder().decode(BridgeStatus.self, from: data) else {
                return
            }
            DispatchQueue.main.async {
                guard let self = self else { return }
                self.status = decoded
                if self.radioPower != .poweringOn && self.radioPower != .poweringOff {
                    self.radioPower = decoded.radio_powered_on ? .on : .off
                } else if self.radioPower == .poweringOn && decoded.radio_powered_on {
                    self.radioPower = .on
                }
                if decoded.freq_hz > 0 {
                    self.freqHz = decoded.freq_hz
                } else if !decoded.radio_powered_on {
                    self.freqHz = 0
                }
            }
        }.resume()
    }

    func toggleRadioPower() {
        if radioPower == .on {
            confirmPowerOff = true
        } else {
            powerOnRadio()
        }
    }

    func powerOnRadio() {
        guard radioPower != .poweringOn && radioPower != .poweringOff else { return }
        radioPower = .poweringOn
        appendLog("发送电台开机指令 (CI-V 18 01)...")

        if isRunning {
            callAdminPost(path: "/power/on", targetState: .on, failFallback: .off)
        } else {
            runOneShotCLI(flag: "-power-on", isPowerOn: true)
        }
    }

    func powerOffRadio() {
        guard radioPower != .poweringOn && radioPower != .poweringOff else { return }
        radioPower = .poweringOff
        appendLog("发送电台关机指令 (CI-V 18 00)...")

        if isRunning {
            callAdminPost(path: "/power/off", targetState: .off, failFallback: .on)
        } else {
            runOneShotCLI(flag: "-power-off", isPowerOn: false)
        }
    }

    private func callAdminPost(path: String, targetState: RadioPowerState, failFallback: RadioPowerState) {
        guard let url = URL(string: "http://127.0.0.1:\(adminPort)\(path)") else {
            radioPower = failFallback
            return
        }
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.timeoutInterval = 3.0
        URLSession.shared.dataTask(with: req) { [weak self] data, resp, err in
            DispatchQueue.main.async {
                guard let self = self else { return }
                if let err = err {
                    self.radioPower = failFallback
                    self.showToast("电源指令失败")
                    self.appendLog("电源指令失败: \(err.localizedDescription)")
                    return
                }
                if let http = resp as? HTTPURLResponse, http.statusCode >= 300 {
                    let body = data.flatMap { String(data: $0, encoding: .utf8) } ?? "HTTP \(http.statusCode)"
                    self.radioPower = failFallback
                    self.showToast("电源指令失败")
                    self.appendLog("电源指令失败: \(body)")
                    return
                }
                if targetState == .off {
                    self.radioPower = .off
                    self.freqHz = 0
                    self.showToast("电台已关机")
                } else {
                    // Wait briefly for IC-7300 CPU boot, then confirm via poll.
                    DispatchQueue.main.asyncAfter(deadline: .now() + 2.5) {
                        if self.radioPower == .poweringOn {
                            self.pollStatus()
                            DispatchQueue.main.asyncAfter(deadline: .now() + 1.0) {
                                if self.radioPower == .poweringOn {
                                    self.radioPower = self.status.radio_powered_on ? .on : .off
                                }
                            }
                        }
                    }
                }
            }
        }.resume()
    }

    private func runOneShotCLI(flag: String, isPowerOn: Bool) {
        let bin = binaryPath
        let cfg = configPath
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            let proc = Process()
            proc.executableURL = URL(fileURLWithPath: bin)
            proc.arguments = ["-config", cfg, flag]
            let pipe = Pipe()
            proc.standardOutput = pipe
            proc.standardError = pipe
            do {
                try proc.run()
                proc.waitUntilExit()
                let data = pipe.fileHandleForReading.readDataToEndOfFile()
                let out = String(data: data, encoding: .utf8) ?? ""
                DispatchQueue.main.async {
                    guard let self = self else { return }
                    for line in out.components(separatedBy: .newlines) where !line.isEmpty {
                        self.appendLog(line)
                    }
                    if proc.terminationStatus == 0 {
                        if isPowerOn {
                            self.radioPower = .on
                            self.showToast("电台已开机")
                            self.probeRadioState()
                        } else {
                            self.radioPower = .off
                            self.freqHz = 0
                            self.showToast("电台已关机")
                        }
                    } else {
                        self.radioPower = .unknown
                        self.showToast(isPowerOn ? "电台开机失败" : "电台关机失败")
                    }
                }
            } catch {
                DispatchQueue.main.async {
                    self?.radioPower = .unknown
                    self?.showToast("操作失败")
                    self?.appendLog("电源操作失败: \(error.localizedDescription)")
                }
            }
        }
    }
}

struct LevelBar: View {
    let title: String
    let value: Int32
    let tint: Color

    var fraction: Double {
        let v = max(0, min(Double(value), 32767.0))
        if v <= 1 { return 0 }
        return min(1.0, log10(1.0 + v / 60.0) / log10(1.0 + 32767.0 / 60.0))
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack {
                Text(title)
                    .font(.caption2)
                    .foregroundColor(.secondary)
                Spacer()
                Text("\(value)")
                    .font(.system(.caption2, design: .monospaced))
                    .foregroundColor(.secondary)
            }
            GeometryReader { geo in
                ZStack(alignment: .leading) {
                    RoundedRectangle(cornerRadius: 3)
                        .fill(Color.secondary.opacity(0.16))
                    RoundedRectangle(cornerRadius: 3)
                        .fill(tint)
                        .frame(width: geo.size.width * fraction)
                }
            }
            .frame(height: 5)
        }
    }
}

struct ContentView: View {
    @ObservedObject var ctrl: BridgeController

    private var radioDotColor: Color {
        if ctrl.status.radio_in_tx { return .red }
        switch ctrl.radioPower {
        case .on: return .green
        case .poweringOn, .poweringOff: return .orange
        case .off, .unknown: return .secondary.opacity(0.45)
        }
    }

    private var radioSubtitle: String {
        switch ctrl.radioPower {
        case .on:
            return ctrl.formattedFreq.isEmpty ? "已开机" : "已开机 · \(ctrl.formattedFreq)"
        case .off:
            return "已关机 / 待机"
        case .poweringOn:
            return "正在发送唤醒前导并启动电台..."
        case .poweringOff:
            return "正在关闭电台电源..."
        case .unknown:
            return "未检测到响应（可点击右侧开机）"
        }
    }

    var body: some View {
        VStack(spacing: 12) {
            // Card 1: IC-7300 Hardware Power
            HStack(spacing: 12) {
                ZStack {
                    if ctrl.radioPower == .poweringOn || ctrl.radioPower == .poweringOff {
                        ProgressView()
                            .controlSize(.small)
                    } else {
                        Circle()
                            .fill(radioDotColor)
                            .frame(width: 10, height: 10)
                    }
                }
                .frame(width: 16, height: 16)

                VStack(alignment: .leading, spacing: 2) {
                    HStack(spacing: 6) {
                        Text("IC-7300 电台电源")
                            .font(.system(size: 13, weight: .semibold))
                        if ctrl.status.radio_in_tx {
                            Text("TX 发射中")
                                .font(.caption2.bold())
                                .padding(.horizontal, 6)
                                .padding(.vertical, 1)
                                .background(Color.red)
                                .foregroundColor(.white)
                                .cornerRadius(4)
                        }
                    }
                    Text(radioSubtitle)
                        .font(.system(.caption, design: .monospaced))
                        .foregroundColor(.secondary)
                }

                Spacer()

                if !ctrl.isRunning && ctrl.radioPower != .poweringOn && ctrl.radioPower != .poweringOff {
                    Button {
                        ctrl.probeRadioState()
                    } label: {
                        Image(systemName: "arrow.clockwise")
                    }
                    .buttonStyle(.borderless)
                    .help("重新检测电台电源状态")
                }

                if ctrl.radioPower == .on {
                    Button {
                        ctrl.confirmPowerOff = true
                    } label: {
                        Label("关机", systemImage: "power")
                            .frame(width: 78)
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.regular)
                } else {
                    Button {
                        ctrl.powerOnRadio()
                    } label: {
                        Label(ctrl.radioPower == .poweringOn ? "开机中" : "开机", systemImage: "power")
                            .frame(width: 78)
                    }
                    .buttonStyle(.borderedProminent)
                    .controlSize(.regular)
                    .disabled(ctrl.radioPower == .poweringOn || ctrl.radioPower == .poweringOff)
                }
            }
            .padding(14)
            .background(Color(NSColor.controlBackgroundColor))
            .cornerRadius(10)
            .overlay(
                RoundedRectangle(cornerRadius: 10)
                    .stroke(Color.secondary.opacity(0.18), lineWidth: 1)
            )
            .alert("确认关闭 IC-7300 电源？", isPresented: $ctrl.confirmPowerOff) {
                Button("取消", role: .cancel) {}
                Button("确认关机", role: .destructive) {
                    ctrl.powerOffRadio()
                }
            } message: {
                Text(ctrl.status.radio_in_tx
                     ? "电台当前处于发射状态，将先强制退回接收再发送 CI-V 关机指令 (18 00)。"
                     : "将向 IC-7300 发送 CI-V 关机指令 (18 00)。")
            }

            // Card 2: LAN Bridge Service + Live Telemetry
            VStack(alignment: .leading, spacing: 10) {
                HStack(spacing: 12) {
                    ZStack {
                        if ctrl.isStopping {
                            ProgressView()
                                .controlSize(.small)
                        } else {
                            Circle()
                                .fill(ctrl.isRunning ? Color.green : Color.secondary.opacity(0.45))
                                .frame(width: 10, height: 10)
                        }
                    }
                    .frame(width: 16, height: 16)

                    VStack(alignment: .leading, spacing: 2) {
                        HStack(spacing: 6) {
                            Text("LAN 桥接服务")
                                .font(.system(size: 13, weight: .semibold))
                            if ctrl.isRunning {
                                Text(ctrl.status.tx_enabled ? "允许发射" : "只读保护")
                                    .font(.caption2)
                                    .padding(.horizontal, 5)
                                    .padding(.vertical, 1)
                                    .background(ctrl.status.tx_enabled ? Color.orange.opacity(0.18) : Color.secondary.opacity(0.15))
                                    .foregroundColor(ctrl.status.tx_enabled ? .orange : .secondary)
                                    .cornerRadius(4)
                            }
                        }
                        Text(ctrl.isRunning
                             ? "运行中 · 伪装 \(ctrl.status.model) · UDP 50001–50003"
                             : "已停止 · UDP 50001–50003")
                            .font(.caption)
                            .foregroundColor(.secondary)
                    }

                    Spacer()

                    if ctrl.isRunning {
                        Button {
                            ctrl.stopService()
                        } label: {
                            Label(ctrl.isStopping ? "停止中" : "停止", systemImage: "stop.fill")
                                .frame(width: 78)
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.regular)
                        .disabled(ctrl.isStopping)
                    } else {
                        Button {
                            ctrl.startService()
                        } label: {
                            Label("启动", systemImage: "play.fill")
                                .frame(width: 78)
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.regular)
                    }
                }

                if ctrl.isRunning {
                    Divider()

                    HStack(spacing: 16) {
                        VStack(alignment: .leading, spacing: 2) {
                            Text("已连客户端")
                                .font(.caption2)
                                .foregroundColor(.secondary)
                            if ctrl.status.client_connected {
                                Text("\(ctrl.status.client_name) (\(ctrl.status.client_ip))")
                                    .font(.system(.caption, design: .monospaced))
                            } else {
                                Text("等待客户端连接...")
                                    .font(.caption)
                                    .foregroundColor(.secondary)
                            }
                        }
                        Spacer()
                        VStack(alignment: .trailing, spacing: 2) {
                            Text("频谱帧率")
                                .font(.caption2)
                                .foregroundColor(.secondary)
                            if ctrl.status.out_fps > 0 {
                                Text(String(format: "%.1f → %.1f fps", ctrl.status.raw_fps, ctrl.status.out_fps))
                                    .font(.system(.caption, design: .monospaced))
                            } else {
                                Text("-- fps")
                                    .font(.system(.caption, design: .monospaced))
                                    .foregroundColor(.secondary)
                            }
                        }
                    }

                    HStack(spacing: 16) {
                        LevelBar(title: "RX 接收音频", value: ctrl.status.rx_peak, tint: .green)
                        LevelBar(title: "TX 发射音频", value: ctrl.status.tx_peak, tint: .orange)
                    }
                }
            }
            .padding(14)
            .background(Color(NSColor.controlBackgroundColor))
            .cornerRadius(10)
            .overlay(
                RoundedRectangle(cornerRadius: 10)
                    .stroke(Color.secondary.opacity(0.18), lineWidth: 1)
            )

            // Microphone permission warning banner if denied
            if !ctrl.micAuthorized {
                HStack(spacing: 8) {
                    Image(systemName: "mic.slash.fill")
                        .foregroundColor(.orange)
                    Text("未获得麦克风权限，接收音频将静音")
                        .font(.caption)
                    Spacer()
                    Button("前往系统设置") {
                        ctrl.openMicrophoneSettings()
                    }
                    .controlSize(.small)
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 8)
                .background(Color.orange.opacity(0.14))
                .cornerRadius(8)
            }

            // Log Header + Live Console
            VStack(alignment: .leading, spacing: 6) {
                HStack {
                    Text("运行日志")
                        .font(.caption.bold())
                        .foregroundColor(.secondary)
                    if !ctrl.toastText.isEmpty {
                        Text("· \(ctrl.toastText)")
                            .font(.caption)
                            .foregroundColor(.accentColor)
                    }
                    Spacer()
                    Button("打开配置") { ctrl.openConfigFile() }
                        .buttonStyle(.link)
                        .font(.caption)
                    Button("清空") { ctrl.clearLogs() }
                        .buttonStyle(.link)
                        .font(.caption)
                }

                ScrollViewReader { proxy in
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: 2) {
                            ForEach(Array(ctrl.logLines.enumerated()), id: \.offset) { idx, line in
                                Text(line)
                                    .font(.system(size: 11, design: .monospaced))
                                    .foregroundColor(.white.opacity(0.9))
                                    .textSelection(.enabled)
                                    .frame(maxWidth: .infinity, alignment: .leading)
                                    .id(idx)
                            }
                        }
                        .padding(8)
                    }
                    .background(Color.black.opacity(0.88))
                    .cornerRadius(8)
                    .onChange(of: ctrl.logLines.count) { _, _ in
                        if let last = ctrl.logLines.indices.last {
                            proxy.scrollTo(last, anchor: .bottom)
                        }
                    }
                }
            }
        }
        .padding(16)
        .frame(minWidth: 500, minHeight: 460)
    }
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate, NSMenuDelegate {
    private var controller: BridgeController!
    private var window: NSWindow!
    private var statusItem: NSStatusItem!

    private var menuRadioStatus: NSMenuItem!
    private var menuServiceStatus: NSMenuItem!
    private var menuServiceToggle: NSMenuItem!
    private var menuPowerOn: NSMenuItem!
    private var menuPowerOff: NSMenuItem!

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.regular)
        controller = BridgeController()

        let hosting = NSHostingView(rootView: ContentView(ctrl: controller))
        window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 520, height: 500),
            styleMask: [.titled, .closable, .miniaturizable, .resizable],
            backing: .buffered,
            defer: false
        )
        window.title = "IcomLanBridge — IC-7300"
        window.contentView = hosting
        window.center()
        window.delegate = self
        window.isReleasedWhenClosed = false
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)

        setupMainMenu()
        setupMenuBar()
    }

    private func setupMainMenu() {
        let mainMenu = NSMenu()

        // App menu (top-left "IcomLanBridge")
        let appMenuItem = NSMenuItem()
        let appMenu = NSMenu(title: "IcomLanBridge")
        appMenu.addItem(NSMenuItem(title: "关于 IcomLanBridge", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: ""))
        appMenu.addItem(.separator())
        let openCfgItem = NSMenuItem(title: "打开配置文件...", action: #selector(menuOpenConfig), keyEquivalent: ",")
        openCfgItem.target = self
        appMenu.addItem(openCfgItem)
        appMenu.addItem(.separator())
        appMenu.addItem(NSMenuItem(title: "隐藏 IcomLanBridge", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h"))
        let hideOthers = NSMenuItem(title: "隐藏其他", action: #selector(NSApplication.hideOtherApplications(_:)), keyEquivalent: "h")
        hideOthers.keyEquivalentModifierMask = [.command, .option]
        appMenu.addItem(hideOthers)
        appMenu.addItem(NSMenuItem(title: "全部显示", action: #selector(NSApplication.unhideAllApplications(_:)), keyEquivalent: ""))
        appMenu.addItem(.separator())
        appMenu.addItem(NSMenuItem(title: "退出 IcomLanBridge", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q"))
        appMenuItem.submenu = appMenu
        mainMenu.addItem(appMenuItem)

        // Edit menu (enables Cmd+C / Cmd+A in the log console)
        let editMenuItem = NSMenuItem()
        let editMenu = NSMenu(title: "编辑")
        editMenu.addItem(NSMenuItem(title: "拷贝", action: #selector(NSText.copy(_:)), keyEquivalent: "c"))
        editMenu.addItem(NSMenuItem(title: "全选", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a"))
        editMenuItem.submenu = editMenu
        mainMenu.addItem(editMenuItem)

        // Control menu
        let ctrlMenuItem = NSMenuItem()
        let ctrlMenu = NSMenu(title: "控制")
        let refreshItem = NSMenuItem(title: "检测电台状态", action: #selector(menuProbeRadio), keyEquivalent: "r")
        refreshItem.target = self
        ctrlMenu.addItem(refreshItem)
        let clearLogItem = NSMenuItem(title: "清空日志", action: #selector(menuClearLogs), keyEquivalent: "k")
        clearLogItem.target = self
        ctrlMenu.addItem(clearLogItem)
        ctrlMenuItem.submenu = ctrlMenu
        mainMenu.addItem(ctrlMenuItem)

        // Window menu (Cmd+W / Cmd+M)
        let winMenuItem = NSMenuItem()
        let winMenu = NSMenu(title: "窗口")
        winMenu.addItem(NSMenuItem(title: "关闭窗口", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w"))
        winMenu.addItem(NSMenuItem(title: "最小化", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m"))
        winMenuItem.submenu = winMenu
        mainMenu.addItem(winMenuItem)

        NSApp.mainMenu = mainMenu
        NSApp.windowsMenu = winMenu
    }

    private func setupMenuBar() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        if let btn = statusItem.button {
            btn.image = NSImage(systemSymbolName: "antenna.radiowaves.left.and.right", accessibilityDescription: "IcomLanBridge")
            btn.toolTip = "IcomLanBridge (IC-7300)"
        }
        let menu = NSMenu()
        menu.delegate = self

        menuRadioStatus = NSMenuItem(title: "电台: 检测中...", action: nil, keyEquivalent: "")
        menuRadioStatus.isEnabled = false
        menuServiceStatus = NSMenuItem(title: "服务: 已停止", action: nil, keyEquivalent: "")
        menuServiceStatus.isEnabled = false

        menu.addItem(menuRadioStatus)
        menu.addItem(menuServiceStatus)
        menu.addItem(.separator())

        let showItem = NSMenuItem(title: "显示主窗口", action: #selector(showWindow), keyEquivalent: "o")
        showItem.target = self
        menu.addItem(showItem)

        menuServiceToggle = NSMenuItem(title: "启动桥接服务", action: #selector(menuToggleService), keyEquivalent: "")
        menuServiceToggle.target = self
        menu.addItem(menuServiceToggle)

        menu.addItem(.separator())

        menuPowerOn = NSMenuItem(title: "电台开机 (CI-V)", action: #selector(menuDoPowerOn), keyEquivalent: "")
        menuPowerOn.target = self
        menu.addItem(menuPowerOn)

        menuPowerOff = NSMenuItem(title: "电台关机 (CI-V)", action: #selector(menuDoPowerOff), keyEquivalent: "")
        menuPowerOff.target = self
        menu.addItem(menuPowerOff)

        menu.addItem(.separator())

        let quitItem = NSMenuItem(title: "退出 IcomLanBridge", action: #selector(menuQuit), keyEquivalent: "q")
        quitItem.target = self
        menu.addItem(quitItem)

        statusItem.menu = menu
    }

    func menuWillOpen(_ menu: NSMenu) {
        switch controller.radioPower {
        case .on:
            let f = controller.formattedFreq
            menuRadioStatus.title = f.isEmpty ? "电台: 已开机" : "电台: 已开机 (\(f))"
        case .off:
            menuRadioStatus.title = "电台: 已关机"
        case .poweringOn:
            menuRadioStatus.title = "电台: 正在开机..."
        case .poweringOff:
            menuRadioStatus.title = "电台: 正在关机..."
        case .unknown:
            menuRadioStatus.title = "电台: 未检测"
        }

        menuServiceStatus.title = controller.isRunning ? "服务: 运行中 (50001–50003)" : "服务: 已停止"
        menuServiceToggle.title = controller.isRunning ? "停止桥接服务" : "启动桥接服务"
        menuPowerOn.isEnabled = (controller.radioPower != .poweringOn && controller.radioPower != .poweringOff)
        menuPowerOff.isEnabled = (controller.radioPower != .poweringOn && controller.radioPower != .poweringOff)
    }

    @objc private func showWindow() {
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc private func menuToggleService() { controller.toggleService() }
    @objc private func menuDoPowerOn()     { controller.powerOnRadio() }
    @objc private func menuOpenConfig()    { controller.openConfigFile() }
    @objc private func menuProbeRadio()    { controller.probeRadioState() }
    @objc private func menuClearLogs()     { controller.clearLogs() }
    @objc private func menuDoPowerOff() {
        showWindow()
        controller.confirmPowerOff = true
    }
    @objc private func menuQuit()          { NSApp.terminate(nil) }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        sender.orderOut(nil)
        return false
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if !flag {
            showWindow()
        }
        return true
    }

    func applicationWillTerminate(_ notification: Notification) {
        controller.stopServiceSynchronouslyForQuit()
    }
}

MainActor.assumeIsolated {
    let app = NSApplication.shared
    let delegate = AppDelegate()
    app.delegate = delegate
    app.run()
}
