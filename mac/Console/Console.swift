// Compile with swiftc -swift-version 5 -parse-as-library -O.
// The launcher owns an exclusive, private clone. Descriptor 4 holds its directory
// lock. Descriptor 3 is unused because the VM has no network device.
import AppKit
import Virtualization
import Darwin

private enum Failure: Error { case invalid }

private func require(_ condition: Bool) throws {
    if !condition { throw Failure.invalid }
}

private let probe = "vms/probe/"
private let control = probe + "control.sock"
private let display = NSRect(x: 0, y: 0, width: 1440, height: 900)

private struct Config: Decodable {
    struct Display: Decodable { let width, height: Int; let unit: String }
    let hardwareModel, ecid: Data
    let cpuCount: Int
    let memorySize: UInt64
    let os: String
    let display: Display

    // Closing any descriptor for this inode releases the process's POSIX lock.
    // Read through the locked descriptor and keep it open until process exit.
    static func locked() throws -> Self {
        var held = stat()
        var directory = stat()
        try require(fstat(4, &held) == 0 && lstat("vms/probe", &directory) == 0)
        try require(directory.st_mode & S_IFMT == S_IFDIR && directory.st_uid == geteuid()
            && directory.st_dev == held.st_dev && directory.st_ino == held.st_ino)
        for name in ["config.json", "nvram.bin", "disk.img"] {
            var info = stat()
            try require(fstatat(4, name, &info, AT_SYMLINK_NOFOLLOW) == 0)
            try require(info.st_mode & S_IFMT == S_IFREG && info.st_nlink == 1 && info.st_uid == geteuid())
        }
        let fd = openat(4, "config.json", O_RDWR | O_NOFOLLOW | O_CLOEXEC)
        var lock = flock(l_start: 0, l_len: 0, l_pid: 0, l_type: Int16(F_WRLCK), l_whence: Int16(SEEK_SET))
        try require(fd >= 0 && fcntl(fd, F_SETLK, &lock) == 0)
        var st = stat()
        try require(fstat(fd, &st) == 0 && st.st_size > 0 && st.st_size <= 65536)
        var data = Data(count: Int(st.st_size))
        let n = data.withUnsafeMutableBytes { read(fd, $0.baseAddress, $0.count) }
        try require(n == data.count)
        return try JSONDecoder().decode(Self.self, from: data)
    }

    func machine() throws -> VZVirtualMachine {
        guard os == "darwin", display.width == 1440, display.height == 900, display.unit == "px",
              let model = VZMacHardwareModel(dataRepresentation: hardwareModel), model.isSupported,
              let id = VZMacMachineIdentifier(dataRepresentation: ecid) else { throw Failure.invalid }
        let platform = VZMacPlatformConfiguration()
        platform.hardwareModel = model
        platform.machineIdentifier = id
        platform.auxiliaryStorage = VZMacAuxiliaryStorage(url: URL(fileURLWithPath: probe + "nvram.bin"))
        let disk = try VZDiskImageStorageDeviceAttachment(
            url: URL(fileURLWithPath: probe + "disk.img"), readOnly: false)
        let gpu = VZMacGraphicsDeviceConfiguration()
        gpu.displays = [VZMacGraphicsDisplayConfiguration(
            widthInPixels: display.width, heightInPixels: display.height, pixelsPerInch: 72)]
        let c = VZVirtualMachineConfiguration()
        c.platform = platform
        c.bootLoader = VZMacOSBootLoader()
        c.cpuCount = cpuCount
        c.memorySize = memorySize
        c.graphicsDevices = [gpu]
        c.keyboards = [VZUSBKeyboardConfiguration()]
        c.pointingDevices = [VZUSBScreenCoordinatePointingDeviceConfiguration()]
        c.storageDevices = [VZVirtioBlockDeviceConfiguration(attachment: disk)]
        c.socketDevices = [VZVirtioSocketDeviceConfiguration()]
        c.entropyDevices = [VZVirtioEntropyDeviceConfiguration()]
        c.networkDevices = []
        c.audioDevices = []
        c.directorySharingDevices = []
        // Match Tart 2.43.0's guest-agent discovery device on this Tart clone.
        // No clipboard, serial stream or host attachment.
        let version = VZVirtioConsolePortConfiguration()
        version.name = "tart-version-2.43.0"
        let console = VZVirtioConsoleDeviceConfiguration()
        console.ports[0] = version
        c.consoleDevices = [console]
        try c.validate()
        return VZVirtualMachine(configuration: c)
    }
}

// Each direction has one bounded buffer. Half-close only after draining it.
// A disconnected peer cannot leave a worker waiting forever for the other end.
private struct Pump {
    let from, to: Int32
    var bytes = [UInt8](repeating: 0, count: 32768)
    var start = 0, end = 0
    var eof = false

    var interest: Int16 { eof ? 0 : Int16(start == end ? POLLIN : POLLOUT) }
    var descriptor: pollfd {
        pollfd(fd: eof ? -1 : (start == end ? from : to), events: interest, revents: 0)
    }

    mutating func step() throws {
        let n: Int
        if start == end {
            n = bytes.withUnsafeMutableBytes { read(from, $0.baseAddress, $0.count) }
            if n == 0 { eof = true; shutdown(to, SHUT_WR) }
            if n > 0 { start = 0; end = n }
        } else {
            n = bytes.withUnsafeBytes { write(to, $0.baseAddress! + start, end - start) }
            try require(n != 0)
            if n > 0 { start += n }
        }
        try require(n >= 0 || errno == EAGAIN || errno == EINTR)
    }
}

private func relay(_ client: Int32, _ guest: Int32) throws {
    for fd in [client, guest] {
        let flags = fcntl(fd, F_GETFL)
        try require(flags >= 0 && fcntl(fd, F_SETFL, flags | O_NONBLOCK) == 0)
    }
    var up = Pump(from: client, to: guest)
    var down = Pump(from: guest, to: client)
    while !up.eof || !down.eof {
        var fds = [up.descriptor, down.descriptor]
        let n = poll(&fds, 2, up.eof || down.eof ? 5000 : -1)
        if n < 0 && errno == EINTR { continue }
        if n <= 0 { return }
        if fds[0].revents != 0 { try up.step() }
        if fds[1].revents != 0 { try down.step() }
    }
}

private final class Bridge {
    private let listener = socket(AF_UNIX, SOCK_STREAM, 0)
    private var bound = stat()
    private var source: DispatchSourceRead?
    private var active = 0

    func start(_ vm: VZVirtualMachine) throws {
        var address = sockaddr_un()
        address.sun_family = sa_family_t(AF_UNIX)
        let size = MemoryLayout<sockaddr_un>.size
        address.sun_len = UInt8(size)
        withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: control.utf8) }
        try require(listener >= 0 && fcntl(listener, F_SETFL, O_NONBLOCK) == 0)
        let rc = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                bind(listener, $0, socklen_t(size))
            }
        }
        try require(rc == 0 && lstat(control, &bound) == 0)
        try require(chmod(control, 0o600) == 0 && listen(listener, 8) == 0)
        let s = DispatchSource.makeReadSource(fileDescriptor: listener, queue: .main)
        s.setEventHandler { [self] in
            let client = accept(listener, nil, nil)
            guard client >= 0 else { return }
            guard active < 16, vm.state == .running,
                  let device = vm.socketDevices.first as? VZVirtioSocketDevice else {
                close(client)
                return
            }
            active += 1
            device.connect(toPort: 8080) { [self] result in
                guard case let .success(connection) = result else {
                    close(client)
                    active -= 1
                    return
                }
                let guest = connection.fileDescriptor
                DispatchQueue.global(qos: .userInitiated).async {
                    try? relay(client, guest)
                    close(client)
                    // VZ owns guest. Keep the connection alive through both directions.
                    DispatchQueue.main.async {
                        connection.close()
                        self.active -= 1
                    }
                }
            }
        }
        source = s
        s.resume()
    }

    func removeSocket() {
        var st = stat()
        if bound.st_ino != 0, lstat(control, &st) == 0,
           st.st_dev == bound.st_dev, st.st_ino == bound.st_ino {
            unlink(control)
        }
    }
}

private struct Event: Decodable {
    let type: String
    let action, code, key, text: String?
    let x, y, dy: Double?
    let shift, alt, ctrl, meta: Bool?

    var modifiers: NSEvent.ModifierFlags {
        var f: NSEvent.ModifierFlags = []
        if shift == true { f.insert(.shift) }
        if alt == true { f.insert(.option) }
        if ctrl == true { f.insert(.control) }
        if meta == true { f.insert(.command) }
        return f
    }
}

private struct Key {
    let number: UInt16
    let plain, shifted: String

    // USB keyboard with the guest's US input source.
    static let table: [String: Key] = {
        var keys: [String: Key] = [:]
        func row(_ names: String, _ codes: [UInt16], _ plain: String, _ shifted: String) {
            let words = names.split(separator: " ")
            for (i, pair) in zip(plain, shifted).enumerated() {
                keys[String(words[i])] = Key(number: codes[i], plain: String(pair.0), shifted: String(pair.1))
            }
        }
        row("Backquote Digit1 Digit2 Digit3 Digit4 Digit5 Digit6 Digit7 Digit8 Digit9 Digit0 Minus Equal",
            [50,18,19,20,21,23,22,26,28,25,29,27,24], "\u{60}1234567890-=", "~!@#$%^&*()_+")
        row("KeyQ KeyW KeyE KeyR KeyT KeyY KeyU KeyI KeyO KeyP BracketLeft BracketRight Backslash",
            [12,13,14,15,17,16,32,34,31,35,33,30,42], "qwertyuiop[]\\", "QWERTYUIOP{}|")
        row("KeyA KeyS KeyD KeyF KeyG KeyH KeyJ KeyK KeyL Semicolon Quote",
            [0,1,2,3,5,4,38,40,37,41,39], "asdfghjkl;'", "ASDFGHJKL:\"")
        row("KeyZ KeyX KeyC KeyV KeyB KeyN KeyM Comma Period Slash Space",
            [6,7,8,9,11,45,46,43,47,44,49], "zxcvbnm,./ ", "ZXCVBNM<>? ")
        let special: [(String, UInt16, String)] = [
            ("Enter",36,"\r"), ("NumpadEnter",76,"\u{3}"), ("Tab",48,"\t"),
            ("Backspace",51,"\u{7F}"), ("Escape",53,"\u{1B}"), ("Delete",117,"\u{F728}"),
            ("ArrowUp",126,"\u{F700}"), ("ArrowDown",125,"\u{F701}"),
            ("ArrowLeft",123,"\u{F702}"), ("ArrowRight",124,"\u{F703}"),
            ("Home",115,"\u{F729}"), ("End",119,"\u{F72B}"),
            ("PageUp",116,"\u{F72C}"), ("PageDown",121,"\u{F72D}")
        ]
        for (name, number, value) in special {
            keys[name] = Key(number: number, plain: value, shifted: value)
        }
        let functions: [UInt16] = [122,120,99,118,96,97,98,100,101,109,103,111]
        for (i, number) in functions.enumerated() {
            let value = String(UnicodeScalar(0xF704 + i)!)
            keys["F\(i + 1)"] = Key(number: number, plain: value, shifted: value)
        }
        return keys
    }()

    static func printable(_ value: String?) -> Key? {
        guard let value, value.utf8.count == 1, let byte = value.utf8.first,
              (32...126).contains(byte) else { return nil }
        return table.values.first { $0.plain == value || $0.shifted == value }
    }
}

private final class Console {
    let view = VZVirtualMachineView(frame: display)
    let window = NSWindow(contentRect: display, styleMask: .borderless, backing: .buffered, defer: false)
    private var held: NSEvent.ModifierFlags = []
    private var dragging = false
    private var eventNumber = 0

    init(_ vm: VZVirtualMachine) throws {
        window.isRestorable = false
        window.ignoresMouseEvents = true
        view.capturesSystemKeys = false
        view.automaticallyReconfiguresDisplay = false
        view.wantsLayer = true
        window.contentView = view
        view.virtualMachine = vm
        try require(window.makeFirstResponder(view) && window.firstResponder === view)
    }

    func frame() throws -> Data {
        view.layoutSubtreeIfNeeded()
        view.displayIfNeeded()
        CATransaction.flush()
        guard let image = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: 1440, pixelsHigh: 900,
            bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
            colorSpaceName: .deviceRGB, bytesPerRow: 5760, bitsPerPixel: 32) else { throw Failure.invalid }
        guard let bytes = image.bitmapData else { throw Failure.invalid }
        memset(bytes, 0, image.bytesPerRow * image.pixelsHigh)
        view.cacheDisplay(in: view.bounds, to: image)
        guard let jpeg = image.representation(using: .jpeg, properties: [.compressionFactor: 0.8]),
              jpeg.count <= 4 * 1024 * 1024 else { throw Failure.invalid }
        return jpeg
    }

    private func sendKey(_ type: NSEvent.EventType, _ code: UInt16, _ chars: String = "") {
        var flags = held
        // Pair the logical flags with the left-side device masks from IOLLEvent.h.
        if held.contains(.control) { flags.insert(.init(rawValue: 0x01)) }
        if held.contains(.shift) { flags.insert(.init(rawValue: 0x02)) }
        if held.contains(.command) { flags.insert(.init(rawValue: 0x08)) }
        if held.contains(.option) { flags.insert(.init(rawValue: 0x20)) }
        if let u = chars.unicodeScalars.first, u.value >= 0xF700 { flags.insert(.function) }
        guard let e = NSEvent.keyEvent(with: type, location: .zero, modifierFlags: flags,
            timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber,
            context: nil, characters: chars, charactersIgnoringModifiers: chars,
            isARepeat: false, keyCode: code) else { return }
        switch type {
        case .keyDown: view.keyDown(with: e)
        case .keyUp: view.keyUp(with: e)
        default: view.flagsChanged(with: e)
        }
    }

    private func modifiers(_ desired: NSEvent.ModifierFlags) {
        let keys: [(NSEvent.ModifierFlags, UInt16)] = [
            (.shift, 56), (.option, 58), (.control, 59), (.command, 55)
        ]
        for (flag, number) in keys where desired.contains(flag) != held.contains(flag) {
            held.formSymmetricDifference(flag)
            sendKey(.flagsChanged, number)
        }
    }

    func input(_ e: Event) {
        switch e.type {
        case "text":
            guard let k = Key.printable(e.text), let value = e.text else { return }
            let saved = held
            modifiers(value == k.plain ? [] : [.shift])
            sendKey(.keyDown, k.number, value)
            sendKey(.keyUp, k.number, value)
            modifiers(saved)
        case "key":
            guard e.action == "down" || e.action == "up" else { return }
            let code = e.code ?? ""
            if ["Shift","Alt","Control","Meta"].contains(where: { code == $0+"Left" || code == $0+"Right" }) {
                modifiers(e.modifiers)
                return
            }
            guard let k = Key.table[code] ?? Key.table[e.key ?? ""] ?? Key.printable(e.key) else { return }
            modifiers(e.modifiers)
            sendKey(e.action == "down" ? .keyDown : .keyUp, k.number,
                    held.contains(.shift) ? k.shifted : k.plain)
        case "pointer", "scroll":
            guard let x = e.x, let y = e.y, (0...1).contains(x), (0...1).contains(y) else { return }
            let point = NSPoint(x: x * (display.width - 1) + 0.5, y: (1 - y) * (display.height - 1) + 0.5)
            if e.type == "scroll" {
                guard let dy = e.dy, dy.isFinite,
                      let wheel = CGEvent(scrollWheelEvent2Source: nil, units: .pixel, wheelCount: 1,
                        wheel1: Int32(max(-32767, min(32767, -dy.rounded()))), wheel2: 0, wheel3: 0)
                else { return }
                let location = window.convertPoint(toScreen: point)
                wheel.location = CGPoint(x: location.x, y: (NSScreen.screens.first?.frame.height ?? 0) - location.y)
                if let event = NSEvent(cgEvent: wheel) { view.scrollWheel(with: event) }
                return
            }
            let type: NSEvent.EventType
            switch e.action {
            case "down" where !dragging: type = .leftMouseDown; eventNumber &+= 1
            case "up" where dragging: type = .leftMouseUp
            case "move": type = dragging ? .leftMouseDragged : .mouseMoved
            default: return
            }
            guard let event = NSEvent.mouseEvent(with: type, location: point, modifierFlags: held,
                timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber,
                context: nil, eventNumber: eventNumber, clickCount: type == .mouseMoved ? 0 : 1,
                pressure: type == .leftMouseDown ? 1 : 0) else { return }
            switch type {
            case .leftMouseDown: dragging = true; view.mouseDown(with: event)
            case .leftMouseUp: dragging = false; view.mouseUp(with: event)
            case .leftMouseDragged: view.mouseDragged(with: event)
            default: view.mouseMoved(with: event)
            }
        default: break
        }
    }
}

@main
private final class Helper: NSObject, VZVirtualMachineDelegate {
    private let bridge = Bridge()
    private let input = DispatchSource.makeReadSource(fileDescriptor: STDIN_FILENO, queue: .main)
    private let output = DispatchQueue(label: "console.frames")
    private let capacity = DispatchSemaphore(value: 2)
    private var signals = [DispatchSourceSignal]()
    private var line = Data()
    private var vm: VZVirtualMachine!
    private var console: Console!
    private var stopping = false

    static func main() {
        umask(0o077)
        signal(SIGPIPE, SIG_IGN)
        let helper = Helper()
        do { try helper.start() } catch { helper.finish(1) }
        withExtendedLifetime(helper) { RunLoop.main.run() }
        helper.finish(1)
    }

    private func start() throws {
        for number in [SIGINT, SIGTERM] {
            signal(number, SIG_IGN)
            let s = DispatchSource.makeSignalSource(signal: number, queue: .main)
            s.setEventHandler { self.cancel() }
            signals.append(s)
            s.resume()
        }
        try require(CommandLine.arguments.count == 1 && VZVirtualMachine.isSupported)
        let app = NSApplication.shared
        try require(app.setActivationPolicy(.prohibited) || app.activationPolicy() == .prohibited)
        vm = try Config.locked().machine()
        vm.delegate = self
        console = try Console(vm)
        try bridge.start(vm)
        input.setEventHandler { self.receive() }
        input.resume()
        vm.start { result in
            if case .failure = result { self.finish(1) }
        }
    }

    private func receive() {
        var bytes = [UInt8](repeating: 0, count: 4096)
        let n = read(STDIN_FILENO, &bytes, bytes.count)
        if n < 0 && (errno == EINTR || errno == EAGAIN) { return }
        guard n > 0 else { cancel(); return }
        for byte in bytes.prefix(n) {
            if byte == 10 {
                autoreleasepool {
                    if String(data: line, encoding: .utf8) != nil,
                       let event = try? JSONDecoder().decode(Event.self, from: line) {
                        process(event)
                    }
                }
                line.removeAll(keepingCapacity: true)
            } else {
                guard line.count < 1024 else { cancel(); return }
                line.append(byte)
            }
        }
    }

    private func process(_ e: Event) {
        guard !stopping, !console.window.isVisible, !console.window.isKeyWindow, !NSApp.isActive
        else { cancel(); return }
        guard e.type == "frame" else {
            if vm.state == .running && console.window.firstResponder === console.view {
                console.input(e)
            }
            return
        }
        guard capacity.wait(timeout: .now()) == .success else { cancel(); return }
        do {
            let data = vm.state == .running ? try console.frame() : Data()
            var length = UInt32(data.count).bigEndian
            var reply = withUnsafeBytes(of: &length) { Data($0) }
            reply.append(data)
            // A blocked reader must never prevent cancellation on the main queue.
            output.async { [packet = reply] in
                defer { self.capacity.signal() }
                do { try FileHandle.standardOutput.write(contentsOf: packet) }
                catch { DispatchQueue.main.async { self.cancel() } }
            }
        } catch { cancel() }
    }

    private func cancel() {
        guard !stopping else { return }
        stopping = true
        input.cancel()
        guard vm.canStop else { finish(1) }
        DispatchQueue.main.asyncAfter(deadline: .now() + 3) { self.finish(1) }
        vm.stop { _ in self.finish(1) }
    }

    private func finish(_ code: Int32) -> Never {
        bridge.removeSocket()
        _exit(code)
    }

    func guestDidStop(_ virtualMachine: VZVirtualMachine) { finish(stopping ? 1 : 0) }
    func virtualMachine(_ virtualMachine: VZVirtualMachine, didStopWithError error: Error) { finish(1) }
}
