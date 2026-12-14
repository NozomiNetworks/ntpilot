#pragma once

#include <cstdint>
#include <optional>

namespace dbgeng_rest
{

// nt!DbgBreakPointWithStatus status arguments (ntddk's
// DBG_STATUS_BUGCHECK_FIRST and DBG_STATUS_BUGCHECK_SECOND; dbgeng.h does not
// expose them). The kernel passes them in rcx, so they survive in the register
// file at the int 3 the debugger is sitting on.
inline constexpr std::uint64_t kDbgStatusBugCheckFirst  = 3;
inline constexpr std::uint64_t kDbgStatusBugCheckSecond = 4;

// Everything known about a break-in at the moment it is classified.
struct BreakInEvidence {
    // ReadBugCheckData returned a nonzero bugcheck code. Authoritative when it
    // is set, but it is populated asynchronously as the kernel enters the
    // bugcheck: its absence proves nothing, which is exactly the race that
    // makes a live bugcheck read as an ordinary boot break.
    bool bugcheck_data_available{false};
    // The DbgBreakPointWithStatus argument still in rcx. Empty when the stop is
    // not a break instruction or the registers could not be read.
    std::optional<std::uint64_t> break_status{};
};

enum class BreakInClass {
    // Not a bugcheck: the existing spontaneous-boot-break policy applies.
    Ordinary,
    // Pre-dump bugcheck break. Resumable: continuing lets the kernel write the
    // crash dump and reboot.
    BugcheckFirst,
    // Post-dump bugcheck break. The kernel parks in KiBugCheckDebugBreak's
    // infinite break loop; no continue can proceed, only a power-cycle.
    BugcheckSecond,
    // A bugcheck proven by bugcheck data alone, with no readable phase. Treated
    // as a bugcheck stop but not as parked, so a resume is still attempted.
    BugcheckUnknownPhase,
};

// Classifies a break-in from whatever evidence is available. The break status
// wins when it names a phase, because it is present in the register file before
// ReadBugCheckData becomes readable; bugcheck data alone still proves a
// bugcheck, just not which of the two breaks it is.
BreakInClass classify_break_in(const BreakInEvidence& evidence);

// True for every class that must be delivered as a bugcheck stop rather than
// continued as an ordinary break.
bool is_bugcheck_class(BreakInClass klass);

// True only for the post-dump break, which /target/resume must refuse.
bool is_parked_bugcheck_class(BreakInClass klass);

const char* break_in_class_name(BreakInClass klass);

} // namespace dbgeng_rest
