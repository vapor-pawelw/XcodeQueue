import Foundation

// A custom or older CLI can include arbitrary strings even in a code field.
// Decode into these small types rather than redacting a copy of the input.
extension DiagnosticReport {
    struct Label: Codable, Equatable, Sendable {
        let value: String

        init(_ value: String) {
            self.value = Self.known.contains(value) ? value : "unknown"
        }

        init(from decoder: Decoder) throws {
            self.init(try decoder.singleValueContainer().decode(String.self))
        }

        func encode(to encoder: Encoder) throws {
            var container = encoder.singleValueContainer()
            try container.encode(value)
        }

        // Stable labels from the queue, doctor and the passive process observer.
        private static let known = Set("""
            slot-1 slot-2 dedicated dedicated_pool main_worktree healthy blocked degraded
            enabled paused maintenance queued staging checking_assets running stopping restoring
            succeeded failed cancelled timed_out snapshot head
            not_repository unregistered registration_unavailable repository_unavailable
            state_unavailable state_missing invalid_state state_write_failed block_unexplained
            asset_check_cancelled asset_check_failed asset_config_invalid asset_diagnostics assets_missing
            invalid_lfs_object missing_lfs_object builder_busy builder_unavailable checkout_unverified
            unsafe_restore isolated_working_directory
            checkout_activity_unverified cancelled_before_staging escaped_processes launch_failed
            maintenance_interrupted maintenance_live maintenance_unverified pool_dispatch_held
            process_group_alive process_identity_failed process_inspection process_inspection_failed
            process_live process_supervision_failed process_unverified restore_failed server_activity_unverified
            slot_unverified snapshot_source_is_builder snapshot_verification_failed stage_failed
            terminated_by_signal tool_activity_unverified unattributed_process wait_timeout
            worker_interrupted worker_stopped xcode_file_list_unreadable
            job_marker builder after_exit before_job before_launch during_job other
            SWBBuildService XCBBuildService ibtool ibtoold actool java bazel bazelisk steve
            xcodebuild xctest swift-frontend swiftc clang swift_worker shell sandbox
            matched client_completion client_evidence client_time survivor_time builder_identity
            process_list process_cwd marked_non_java jvm_parent jvm_group jvm_session jvm_exiting
            jvm_arguments jvm_changed jvm_executable workspace_cwd embedded_java java_path
            server_pid_file server_cmdline jar_flag layout_flags product_name jvm_title server_jar
            workspace_root install_link server_directory server_directory_access server_info_file
            server_info_access server_info_size server_info_read server_info_changed server_info_format
            socket_list socket_limit socket_read socket_record_size socket_listener socket_connect
            output_base_path startup_record workspace_record interrupted identity_unspecified
            client_connected client_unconfirmed client_present ambiguous_flags group_active
            group_unreadable group_changed processes_changed processes_changed_after_command
            servers_changed_after_command replacement_server launch_mismatch tool_record_unreadable
            location_record_unreadable scan_unavailable partial_observation not_recorded not_used
            no_live_candidates live_records_match retired_records_match retirement_unconfirmed
            no_bazel_probe server_files_present output_base_not_found recorded_base_changed
            server_identity base_identity incomplete worker_record_unconfirmed retired_server_changed
            later_or_stale_client file_changed not_regular unexpected_link_count metadata_unavailable
            hint_mismatch hint_unavailable other_workspace multiple_output_bases search_incomplete
            search_root_unavailable startup_lock_unavailable startup_busy startup_record_unavailable
            unverified command_deadline command_disabled command_exit command_frame command_headers
            command_identity command_incomplete command_pid command_read command_reply command_size
            command_status command_transport
            """.split(whereSeparator: \.isWhitespace).map(String.init))
    }

    /// Legacy opaque references and CLI options never leave the app.
    struct JobNumber: Codable, Equatable, Sendable {
        let value: String

        init?(_ raw: String) {
            guard raw.utf8.count <= 24, raw.hasPrefix("job-"),
                  let number = UInt64(raw.dropFirst(4)), number > 0, raw == "job-\(number)" else { return nil }
            value = raw
        }

        init(from decoder: Decoder) throws {
            let input = try decoder.singleValueContainer()
            guard let job = Self(try input.decode(String.self)) else {
                throw DecodingError.dataCorruptedError(in: input, debugDescription: "Expected a public job number")
            }
            self = job
        }

        func encode(to encoder: Encoder) throws {
            var container = encoder.singleValueContainer()
            try container.encode(value)
        }
    }

    /// Old doctor responses use an opaque ID for the running job. Preserve
    /// the fact that the builder is busy without publishing the identifier.
    struct ActiveReference: Codable, Equatable, Sendable {
        private let number: JobNumber?

        init(from decoder: Decoder) throws {
            number = JobNumber(try decoder.singleValueContainer().decode(String.self))
        }

        func encode(to encoder: Encoder) throws {
            var container = encoder.singleValueContainer()
            try container.encode(number?.value ?? "opaque")
        }
    }

    struct Reason: Codable, Equatable, Sendable {
        let code: Label
    }

    struct Builder: Codable, Equatable, Sendable {
        let mode: Label
        let health: Label
        let blockReason: Reason?
    }

    struct Slot: Codable, Equatable, Sendable {
        let id: Label
        let health: Label
        let checkoutVerified: Bool
        let activeJobId: ActiveReference?
        let blockReason: Reason?
    }

    struct BlockingJob: Codable, Equatable, Sendable {
        let slot: Label?
        let job: JobNumber
        let outcome: Label?
        let exitCode: Int?
        let diagnosticCode: Label?
        let recheckAvailable: Bool
    }

    struct Doctor: Codable, Sendable {
        let schemaVersion: Int
        let builder: Builder?
        let paused: Bool?
        let checkoutVerified: Bool?
        let readyToEdit: Bool
        let dispatchState: Label?
        let dispatchHeld: Bool?
        let maintenanceActive: Bool
        let activeJobId: ActiveReference?
        let activeJobIds: [ActiveReference]?
        let queuedCount: Int?
        let blockingJobs: [BlockingJob]?
        let builders: [Slot]?
        let diagnostics: [Reason]
    }

    struct ProcessReport: Encodable, Sendable {
        let job: JobNumber
        var bazel: Bazel?
        var error: String?
    }

    struct Bazel: Codable, Sendable {
        let schemaVersion: Int
        let job: JobNumber
        let slot: Label
        let block: Label
        let atExit: Label
        let logSurvivors: [Label]?
        let observation: Label
        let bazelClientRecorded: Bool
        let launchMatches: Bool
        let groupMembers: Int
        let marked: Int
        let unknown: Int
        let candidates: [Candidate]?
        let omitted: Int?
        let outputBase: Label?
        let workerRecord: Label?
        let clientRecordIssue: Label?
        let clientRecordOffsetMs: Int64?
    }

    struct Candidate: Codable, Sendable {
        let source: Label
        let kind: Label
        let started: Label
        let check: Label
        let exitLogMatch: Bool?
        let serverChild: Bool?
        let persistentWorkerFlag: Bool?
    }
}
