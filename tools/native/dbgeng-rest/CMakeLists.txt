cmake_minimum_required(VERSION 3.20)
project(dbgeng_rest LANGUAGES CXX)

if(NOT WIN32)
  message(WARNING "dbgeng-rest is intended for Windows builds; generated as a skeleton only")
endif()

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

set(DBGENG_REST_LIB_SOURCES
  src/debug_engine_stub.cpp
  src/state_cache.cpp
  src/bugcheck_classification.cpp
  src/command_capture.cpp
  src/engine_session.cpp
  src/helper_api.cpp
  src/http_contract.cpp
  src/http_server.cpp
)

if(WIN32)
  list(APPEND DBGENG_REST_LIB_SOURCES src/debug_engine_dbgeng_windows.cpp)
endif()

find_package(Threads REQUIRED)

add_library(dbgeng-rest-lib STATIC ${DBGENG_REST_LIB_SOURCES})
target_include_directories(dbgeng-rest-lib PUBLIC include)
# third_party (cpp-httplib, nlohmann/json) as SYSTEM so their headers do not
# trip our strict warning flags.
target_include_directories(dbgeng-rest-lib SYSTEM PUBLIC third_party)
target_compile_definitions(dbgeng-rest-lib PUBLIC NOMINMAX WIN32_LEAN_AND_MEAN)

if(MSVC)
  target_compile_options(dbgeng-rest-lib PRIVATE /W4 /permissive-)
else()
  target_compile_options(dbgeng-rest-lib PRIVATE -Wall -Wextra -Wpedantic)
endif()

target_link_libraries(dbgeng-rest-lib PUBLIC Threads::Threads)
if(WIN32)
  target_link_libraries(dbgeng-rest-lib PUBLIC ws2_32)
endif()

add_executable(dbgeng-rest src/main.cpp)
target_link_libraries(dbgeng-rest PRIVATE dbgeng-rest-lib)
if(WIN32 AND CMAKE_CXX_COMPILER_ID STREQUAL "GNU")
  target_link_options(dbgeng-rest PRIVATE -static -static-libgcc -static-libstdc++)
endif()

enable_testing()
add_executable(dbgeng-rest-tests tests/test_main.cpp)
target_link_libraries(dbgeng-rest-tests PRIVATE dbgeng-rest-lib)
if(WIN32 AND CMAKE_CXX_COMPILER_ID STREQUAL "GNU")
  target_link_options(dbgeng-rest-tests PRIVATE -static -static-libgcc -static-libstdc++)
endif()
if(MSVC)
  target_compile_options(dbgeng-rest-tests PRIVATE /W4 /permissive-)
else()
  target_compile_options(dbgeng-rest-tests PRIVATE -Wall -Wextra -Wpedantic)
endif()

# One ctest entry per test case. This list must stay in sync with the
# registry in tests/test_main.cpp main(); running an unknown name makes
# the test binary exit(2), so typos here fail in CI.
set(DBGENG_REST_TEST_CASES
  resume_guard_covers_compound_commands
  break_in_classification
  stub_session_lifecycle_and_dispatcher
  fake_engine_bugcheck_timeout
  target_status_uses_cached_snapshot
  fake_engine_query_failure_marks_session_failed
  fake_engine_reset_restarts_session
  detach_clears_stale_stop_reason
  fake_engine_failure_surfaces_on_operations
  unresponsive_interrupt_latches_until_real_event
  parked_bugcheck_resume_maps_target_unresponsive
  scripted_engine_sequence
  scripted_reconnect_recovery_sequence
  scripted_failure_then_reset_recovery
  starting_session_rejects_control_operations_without_worker_queueing
  wedged_worker_bounds_and_skips_stale_tasks
  inner_worker_unresponsive_is_sticky_and_unknown
  worker_unresponsive_command_route_is_distinct_from_timeout
  attach_alone_is_not_wire_reachable
  landed_break_in_is_wire_reachable
  failed_probe_is_not_wire_reachable
  session_transition_withdraws_wire_reachability
  status_json_always_reports_reachability
  attach_probe_verifies_debuggee_and_resumes
  attach_probe_unresponsive_debuggee_still_attaches
  attach_probe_resume_failure_still_attaches
  attach_probe_skipped_when_attach_delivers_stop
  attach_probe_surfaces_real_stop_instead_of_resuming
  attach_is_always_non_breaking
  status_refresh_cannot_retire_recorded_stop
  http_server_integration
)
foreach(case_name IN LISTS DBGENG_REST_TEST_CASES)
  add_test(NAME dbgeng-rest-tests.${case_name}
           COMMAND dbgeng-rest-tests ${case_name})
endforeach()
add_test(NAME dbgeng-rest-tests.list_check
         COMMAND dbgeng-rest-tests --list-tests)

if(NOT WIN32)
  add_test(NAME dbgeng-rest-lifeline
           COMMAND ${CMAKE_CURRENT_SOURCE_DIR}/tests/lifeline_test.sh $<TARGET_FILE:dbgeng-rest>)
endif()
