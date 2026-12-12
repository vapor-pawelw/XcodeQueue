import Foundation

extension Job {
    /// Older CLIs can omit these fields even for snapshot or isolated jobs.
    public var inputLabel: String? { sourceMode == "snapshot" ? "Snapshot" : nil }
    public var isolationLabel: String? { isolated.map { $0 ? "Yes" : "No" } }

    /// Only include job identity, source and state. Even a display title or
    /// completion note can contain private arguments or diagnostic output.
    public func agentSummary(repositoryPath: String?) -> String {
        var fields = [("XcodeQueue job", reference)]
        if let repositoryPath, repositoryPath != sourcePath {
            fields.append(("Repository", repositoryPath))
        }
        fields.append(("Worktree", sourcePath))
        if let workingDir { fields.append(("Working directory", workingDir)) }
        fields.append(("Commit", commit))
        if let inputLabel { fields.append(("Input", inputLabel)) }
        if let isolationLabel { fields.append(("Isolated", isolationLabel)) }
        switch state {
        case .phase(let phase): fields.append(("Phase", phase.rawValue))
        case .outcome(let outcome): fields.append(("Outcome", outcome.rawValue))
        }
        if let exitCode { fields.append(("Exit code", String(exitCode))) }
        return fields.map { "\($0): \(singleLine($1))" }.joined(separator: "\n")
    }
}

/// Keep each field on one line, including paths with Unicode line separators.
/// Escape literal backslashes too so a filename containing "\n" stays distinct.
private func singleLine(_ value: String) -> String {
    var result = ""
    for scalar in value.unicodeScalars {
        switch scalar {
        case "\\", "\n", "\r", "\t":
            result += scalar.escaped(asASCII: false)
        case _ where CharacterSet.controlCharacters.contains(scalar) || CharacterSet.newlines.contains(scalar):
            result += "\\u{\(String(scalar.value, radix: 16))}"
        default:
            result.unicodeScalars.append(scalar)
        }
    }
    return result
}
