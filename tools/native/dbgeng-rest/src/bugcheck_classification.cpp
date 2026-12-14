#include "dbgeng_rest/bugcheck_classification.h"

namespace dbgeng_rest
{

BreakInClass classify_break_in(const BreakInEvidence& evidence)
{
    if (evidence.break_status.has_value()) {
        if (*evidence.break_status == kDbgStatusBugCheckSecond) {
            return BreakInClass::BugcheckSecond;
        }
        if (*evidence.break_status == kDbgStatusBugCheckFirst) {
            return BreakInClass::BugcheckFirst;
        }
    }
    if (evidence.bugcheck_data_available) {
        return BreakInClass::BugcheckUnknownPhase;
    }
    return BreakInClass::Ordinary;
}

bool is_bugcheck_class(BreakInClass klass)
{
    return klass != BreakInClass::Ordinary;
}

bool is_parked_bugcheck_class(BreakInClass klass)
{
    return klass == BreakInClass::BugcheckSecond;
}

const char* break_in_class_name(BreakInClass klass)
{
    switch (klass) {
        case BreakInClass::BugcheckFirst:
            return "bugcheck-first";
        case BreakInClass::BugcheckSecond:
            return "bugcheck-second";
        case BreakInClass::BugcheckUnknownPhase:
            return "bugcheck-unknown-phase";
        case BreakInClass::Ordinary:
            break;
    }
    return "ordinary";
}

} // namespace dbgeng_rest
