#pragma once
#include <abstraction/resource/rec.h>
#include <abstraction/ipc/frame.hpp>
#include <optional>
#include <string>
#include <utility>

namespace abstraction::resource::client {

// Table and leases are the same running service on one endpoint; the frame's
// service field, not the endpoint, selects Table or Leases. Resolve a client
// or deliberately supply its endpoint before constructing it. A call returns
// the generated result, and the caller reads its outcome: only ok carries
// data.

// Read-only: who holds how much of a scarce resource on this machine, verified
// by the instrument or claimed by the holder (CONTRACT.md RES-T1..RES-T5). It
// measures nothing itself.
class TableClient {
public:
    explicit TableClient(std::string endpoint) : transport_(std::move(endpoint), ipc::kDefaultCallBudgetMs, ipc::kDefaultMaxFrame) {}
    // Explicit operation scope; copies retain the same absolute deadline.
    TableClient(std::string endpoint, ipc::Deadline deadline) : transport_(std::move(endpoint), deadline, ipc::kDefaultMaxFrame) {}
    TableClient with_server_expectation(std::optional<ipc::ServerExpectation> server) const {
        auto copy = *this; copy.transport_ = transport_.with_server_expectation(std::move(server)); return copy;
    }
    TableClient with_cancellation(ipc::CancellationToken token) const {
        auto copy = *this; copy.transport_ = transport_.with_cancellation(std::move(token)); return copy;
    }

    // The resources this machine's instrument and adapters can report.
    ResourcesResult resources() const {
        auto transport = transport_;
        ::abstraction::resource::TableClient<ipc::FrameTransport> raw(transport);
        return raw.resources();
    }
    // Who holds resource now. fresh reads the instrument again; otherwise the
    // last sample within its age bound (RES-T2). Gated by
    // abstraction.resource/table.read on resource account; a program always
    // sees its own rows, and capacity/held/observed/instrument describe the
    // machine to every caller (RES-T4).
    HoldersResult holders(const std::string& resource, bool fresh = false) const {
        auto transport = transport_;
        ::abstraction::resource::TableClient<ipc::FrameTransport> raw(transport);
        return raw.holders(resource, fresh);
    }
private:
    ipc::FrameTransport transport_;
};

// Leases on a scarce resource, asked back on demand (CONTRACT.md RES-L1..RES-L5,
// RES-A1). An app running OA's integration holds leases; memory no lease
// covers is foreign and never asked to yield. Version 1 kills nothing.
class LeasesClient {
public:
    explicit LeasesClient(std::string endpoint) : transport_(std::move(endpoint), ipc::kDefaultCallBudgetMs, ipc::kDefaultMaxFrame) {}
    LeasesClient(std::string endpoint, ipc::Deadline deadline) : transport_(std::move(endpoint), deadline, ipc::kDefaultMaxFrame) {}
    LeasesClient with_server_expectation(std::optional<ipc::ServerExpectation> server) const {
        auto copy = *this; copy.transport_ = transport_.with_server_expectation(std::move(server)); return copy;
    }
    LeasesClient with_cancellation(ipc::CancellationToken token) const {
        auto copy = *this; copy.transport_ = transport_.with_cancellation(std::move(token)); return copy;
    }

    // Asks for amount bytes of resource for the bound caller, waiting up to
    // wait_ms (0..120000) for holders to yield. Returns the typed outcome and
    // every holder the service asked, whatever the outcome (RES-L1..RES-L3).
    AcquireResult acquire(const std::string& resource, std::int64_t amount, std::int64_t wait_ms) const {
        auto transport = transport_;
        ::abstraction::resource::LeasesClient<ipc::FrameTransport> raw(transport);
        return raw.acquire(resource, amount, wait_ms);
    }
    // Extends renew_by of the bound caller's own lease.
    LeaseChangeResult renew(const std::string& lease) const {
        auto transport = transport_;
        ::abstraction::resource::LeasesClient<ipc::FrameTransport> raw(transport);
        return raw.renew(lease);
    }
    // Ends the bound caller's own lease now.
    LeaseChangeResult release(const std::string& lease) const {
        auto transport = transport_;
        ::abstraction::resource::LeasesClient<ipc::FrameTransport> raw(transport);
        return raw.release(lease);
    }
    // Names what the bound caller's own lease holds, as app: model, for a
    // person reading the machine's memory. At most 200 bytes on one line;
    // empty clears it.
    LeaseChangeResult label(const std::string& lease, const std::string& text) const {
        auto transport = transport_;
        ::abstraction::resource::LeasesClient<ipc::FrameTransport> raw(transport);
        return raw.label(lease, text);
    }
    // Yield requests addressed to the bound caller since cursor, waiting up to
    // wait_ms (0..30000) for one.
    ObserveResult observe(const std::string& cursor, std::int64_t wait_ms) const {
        auto transport = transport_;
        ::abstraction::resource::LeasesClient<ipc::FrameTransport> raw(transport);
        return raw.observe(cursor, wait_ms);
    }
    // Records the bound caller's answer to one yield request. yielded is
    // confirmed against the instrument before the asker is told (RES-L3).
    AnswerCallResult answer(const std::string& request, YieldAnswer answer_value, const std::string& reason) const {
        auto transport = transport_;
        ::abstraction::resource::LeasesClient<ipc::FrameTransport> raw(transport);
        return raw.answer(request, answer_value, reason);
    }
private:
    ipc::FrameTransport transport_;
};

}
