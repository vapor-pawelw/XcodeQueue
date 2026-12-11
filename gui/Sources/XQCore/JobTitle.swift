import Foundation

/// A compact, recognizable label derived from a job's argv. Display only: the
/// full argv stays available separately and is never rebuilt from this.
public struct JobTitle: Equatable, Sendable {
    /// One line: the program and the part of its arguments that identifies the work.
    public var headline: String
    /// Optional second line such as configuration or destination.
    public var detail: String?

    public init(headline: String, detail: String? = nil) {
        self.headline = headline; self.detail = detail
    }

    public static let unnamed = JobTitle(headline: "Unnamed job")

    public init(argv: [String]) {
        self = JobTitleParser(argv: argv).title
    }
}

private struct JobTitleParser {
    let argv: [String]

    private static let launchWrappers: Set<String> = [
        "env", "xcrun", "time", "nice", "caffeinate", "command", "exec", "arch", "nohup",
    ]
    /// Wrapper options that take a separate value.
    private static let wrapperValueFlags: Set<String> = [
        "-sdk", "--sdk", "-toolchain", "--toolchain", "-n", "-u", "-S", "-i", "-t",
    ]
    private static let interpreters: Set<String> = [
        "sh", "bash", "zsh", "dash", "ksh", "python", "python3", "ruby", "node", "perl", "deno", "bun",
    ]
    private static let xcodebuildActions: Set<String> = [
        "build", "test", "build-for-testing", "test-without-building", "archive", "clean",
        "analyze", "install", "installsrc", "installhdrs", "docbuild", "exportArchive",
    ]
    private static let xcodebuildValueFlags: Set<String> = [
        "-scheme", "-workspace", "-project", "-target", "-destination", "-configuration",
        "-sdk", "-testPlan", "-derivedDataPath", "-resultBundlePath", "-archivePath",
        "-exportPath", "-exportOptionsPlist", "-xcconfig", "-arch", "-toolchain", "-jobs",
        "-parallelizeTargets", "-skip-testing", "-only-testing", "-destination-timeout",
        "-clonedSourcePackagesDirPath", "-packageCachePath", "-xctestrun", "-resultStreamPath",
    ]
    private static let bazelValueFlags: Set<String> = [
        "-c", "--config", "--compilation_mode", "--jobs", "-j", "--platforms", "--test_filter",
    ]

    var title: JobTitle {
        var args = argv
        // Leading VAR=value assignments and launch wrappers are not the work.
        while let head = args.first {
            if Self.isAssignment(head) { args.removeFirst(); continue }
            let name = Self.basename(head)
            guard Self.launchWrappers.contains(name), args.count > 1 else { break }
            args.removeFirst()
            while let next = args.first, next.hasPrefix("-") || Self.isAssignment(next) {
                args.removeFirst()
                if Self.wrapperValueFlags.contains(next), !args.isEmpty { args.removeFirst() }
            }
        }
        guard let head = args.first else { return argv.isEmpty ? .unnamed : Self.generic(argv) }
        let program = Self.basename(head)
        let rest = Array(args.dropFirst())
        if program == "xcodebuild" { return xcodebuild(rest) }
        if program.hasPrefix("bazel") { return bazel(program: program, rest) }
        let family = String(program.reversed().drop { $0.isNumber || $0 == "." }.reversed())
        if Self.interpreters.contains(program) || Self.interpreters.contains(family) {
            return interpreter(program: program, rest)
        }
        return Self.generic(args)
    }

    // MARK: xcodebuild

    private func xcodebuild(_ args: [String]) -> JobTitle {
        var actions: [String] = []
        var values: [String: String] = [:]
        var informational: String?
        var i = 0
        while i < args.count {
            let arg = args[i]; i += 1
            if arg.hasPrefix("-") {
                if Self.xcodebuildValueFlags.contains(arg), i < args.count {
                    // Repeatable flags keep their first value; it is a label, not a record.
                    if values[arg] == nil { values[arg] = args[i] }
                    i += 1
                } else if arg == "-showBuildSettings" || arg == "-list" || arg == "-showdestinations" || arg == "-version" {
                    informational = String(arg.dropFirst())
                }
                continue
            }
            if Self.xcodebuildActions.contains(arg), !actions.contains(arg) { actions.append(arg) }
        }
        let action = actions.isEmpty ? (informational ?? "build") : actions.joined(separator: " ")
        let subject = values["-scheme"] ?? values["-target"]
            ?? (values["-workspace"] ?? values["-project"]).map { Self.stem($0) }
        let headline = (["xcodebuild", action] + (subject.map { [$0] } ?? [])).joined(separator: " ")
        var parts: [String] = []
        if let plan = values["-testPlan"] { parts.append(plan) }
        if let config = values["-configuration"] { parts.append(config) }
        if let destination = values["-destination"] { parts.append(Self.destinationLabel(destination)) }
        // A scheme title already names the build; the workspace helps tell
        // sibling projects apart when it is not the subject.
        if let scheme = values["-scheme"], let container = values["-workspace"] ?? values["-project"],
           Self.stem(container) != scheme {
            parts.insert(Self.stem(container), at: 0)
        }
        return JobTitle(headline: headline, detail: parts.isEmpty ? nil : parts.joined(separator: " · "))
    }

    private static func destinationLabel(_ value: String) -> String {
        let fields = value.split(separator: ",").reduce(into: [String: String]()) { result, pair in
            let kv = pair.split(separator: "=", maxSplits: 1).map(String.init)
            if kv.count == 2 { result[kv[0].trimmingCharacters(in: .whitespaces)] = kv[1] }
        }
        return fields["name"] ?? fields["platform"] ?? fields["id"] ?? truncate(value, to: 32)
    }

    // MARK: Bazel

    private func bazel(program: String, _ args: [String]) -> JobTitle {
        var i = 0
        // Startup options such as --output_base=... precede the command.
        while i < args.count, args[i].hasPrefix("-") { i += 1 }
        guard i < args.count else { return Self.generic([program] + args) }
        let command = args[i]; i += 1
        var targets: [String] = []
        var configs: [String] = []
        var passthrough = false
        while i < args.count {
            let arg = args[i]; i += 1
            if arg == "--" { passthrough = true; if command == "run" { break }; continue }
            if arg.hasPrefix("-") && !passthrough {
                if let eq = arg.firstIndex(of: "="), arg.hasPrefix("--config") || arg.hasPrefix("--compilation_mode") {
                    configs.append(String(arg[arg.index(after: eq)...]))
                } else if Self.bazelValueFlags.contains(arg), i < args.count {
                    if arg == "-c" || arg == "--config" || arg == "--compilation_mode" { configs.append(args[i]) }
                    i += 1
                }
                continue
            }
            if arg.hasPrefix("-") { continue } // negative target pattern
            targets.append(arg)
        }
        var headline = "\(program == "bazelisk" ? "bazel" : program) \(command)"
        if let first = targets.first {
            headline += " " + Self.truncate(first, to: 48)
            if targets.count > 1 { headline += " +\(targets.count - 1)" }
        }
        return JobTitle(headline: headline, detail: configs.isEmpty ? nil : configs.joined(separator: " · "))
    }

    // MARK: Interpreters and scripts

    private func interpreter(program: String, _ args: [String]) -> JobTitle {
        var rest = args[...]
        while let flag = rest.first, flag.hasPrefix("-") {
            rest = rest.dropFirst()
            if flag == "-c" || flag == "-e" {
                let snippet = rest.first.map { Self.snippet($0) } ?? ""
                return JobTitle(headline: snippet.isEmpty ? "\(program) \(flag)" : "\(program) \(flag) · \(snippet)")
            }
            if flag == "-m", let module = rest.first {
                return Self.generic([program + " -m", module] + rest.dropFirst())
            }
        }
        guard let script = rest.first else { return JobTitle(headline: program) }
        return Self.generic([script] + rest.dropFirst())
    }

    // MARK: Shared

    static func generic(_ args: [String]) -> JobTitle {
        guard let head = args.first else { return .unnamed }
        let program = basename(head)
        let shown = args.dropFirst().prefix(3).map { truncate(shortArgument($0), to: 32) }
        var headline = ([program] + shown).joined(separator: " ")
        if args.count > 4 { headline += " …" }
        return JobTitle(headline: headline)
    }

    private static func shortArgument(_ arg: String) -> String {
        guard arg.contains("/"), !arg.contains("="), !arg.hasPrefix("//"), !arg.hasPrefix("@") else { return arg }
        return basename(arg)
    }

    private static func snippet(_ script: String) -> String {
        let line = script.split(whereSeparator: \.isNewline).first.map(String.init) ?? script
        return truncate(line.trimmingCharacters(in: .whitespaces), to: 48)
    }

    static func basename(_ path: String) -> String {
        let name = (path as NSString).lastPathComponent
        return name.isEmpty ? path : name
    }

    static func stem(_ path: String) -> String {
        ((path as NSString).lastPathComponent as NSString).deletingPathExtension
    }

    static func isAssignment(_ arg: String) -> Bool {
        guard let eq = arg.firstIndex(of: "="), eq != arg.startIndex else { return false }
        return arg[..<eq].allSatisfy { $0.isLetter || $0.isNumber || $0 == "_" }
            && !(arg.first?.isNumber ?? false)
    }

    static func truncate(_ s: String, to limit: Int) -> String {
        s.count <= limit ? s : String(s.prefix(limit - 1)) + "…"
    }
}
