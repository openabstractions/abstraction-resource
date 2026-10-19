//! Hand-written typed client over the generated abstraction.resource records,
//! following the Go client package (go/client): a thin wrapper that reads
//! table@1 and calls leases@1 through the shared framed transport. It
//! measures nothing itself.
pub use abstraction_frame::FrameTransport;
#[path = "../../rs/abstraction/resource/rec.rs"]
pub mod wire;

pub use wire::{
    service_error_code, AcquireOutcome, AcquireResult, AnswerCallResult, AnswerResult, CallError, Evidence,
    Holder, HoldersResult, Lease, LeaseChange, LeaseChangeResult, ObserveResult, Refusal, ResourceCallOutcome,
    ResourceList, ResourceState, ResourcesResult, ServiceError, YieldAnswer, YieldPage, YieldRecord,
    YieldRequest, KNOWN_RESOURCES, RESOURCE_ERROR_CODES,
};

// Table and leases are the one running service on one endpoint, which the
// caller resolves or supplies with its transport; the frame's service field
// selects the profile. A call returns the generated result, and the caller
// reads its outcome: only ok carries data.

/// Read-only: who holds how much of a scarce resource on this machine,
/// verified by the instrument or claimed by the holder (CONTRACT.md
/// RES-T1..RES-T5). It measures nothing itself.
pub struct TableClient<T> {
    transport: T,
}

impl<T> TableClient<T> {
    pub fn new(transport: T) -> Self {
        Self { transport }
    }
    pub fn transport(&self) -> &T {
        &self.transport
    }
}

impl<T: FrameTransport> TableClient<T> {
    /// The resources this machine's instrument and adapters can report.
    pub fn resources(&self) -> Result<ResourcesResult, CallError<T::Error>> {
        use wire::Table;
        wire::TableClient::new(&self.transport).resources()
    }
    /// Who holds resource now. fresh reads the instrument again; otherwise the
    /// last sample within its age bound (RES-T2). Gated by
    /// abstraction.resource/table.read on resource account; a program always
    /// sees its own rows, and capacity/held/observed/instrument describe the
    /// machine to every caller (RES-T4).
    pub fn holders(
        &self,
        resource: impl Into<String>,
        fresh: bool,
    ) -> Result<HoldersResult, CallError<T::Error>> {
        use wire::Table;
        wire::TableClient::new(&self.transport).holders(resource.into(), fresh)
    }
}

/// Leases on a scarce resource, asked back on demand (CONTRACT.md
/// RES-L1..RES-L5, RES-A1). An app running OA's integration holds leases;
/// memory no lease covers is foreign and never asked to yield. Version 1
/// kills nothing and boosts nothing.
pub struct LeasesClient<T> {
    transport: T,
}

impl<T> LeasesClient<T> {
    pub fn new(transport: T) -> Self {
        Self { transport }
    }
    pub fn transport(&self) -> &T {
        &self.transport
    }
}

impl<T: FrameTransport> LeasesClient<T> {
    /// Asks for amount bytes of resource for the bound caller, waiting up to
    /// wait_ms (0..120000) for holders to yield. Returns the typed outcome and
    /// every holder the service asked, whatever the outcome (RES-L1..RES-L3).
    pub fn acquire(
        &self,
        resource: impl Into<String>,
        amount: i64,
        wait_ms: i64,
    ) -> Result<AcquireResult, CallError<T::Error>> {
        use wire::Leases;
        wire::LeasesClient::new(&self.transport).acquire(resource.into(), amount, wait_ms)
    }
    /// Extends renew_by of the bound caller's own lease.
    pub fn renew(&self, lease: impl Into<String>) -> Result<LeaseChangeResult, CallError<T::Error>> {
        use wire::Leases;
        wire::LeasesClient::new(&self.transport).renew(lease.into())
    }
    /// Ends the bound caller's own lease now.
    pub fn release(&self, lease: impl Into<String>) -> Result<LeaseChangeResult, CallError<T::Error>> {
        use wire::Leases;
        wire::LeasesClient::new(&self.transport).release(lease.into())
    }
    /// Names what the bound caller's own lease holds, as app: model, for a
    /// person reading the machine's memory. At most 200 bytes on one line;
    /// empty clears it.
    pub fn label(
        &self,
        lease: impl Into<String>,
        text: impl Into<String>,
    ) -> Result<LeaseChangeResult, CallError<T::Error>> {
        use wire::Leases;
        wire::LeasesClient::new(&self.transport).label(lease.into(), text.into())
    }
    /// Yield requests addressed to the bound caller since cursor, waiting up
    /// to wait_ms (0..30000) for one.
    pub fn observe(
        &self,
        cursor: impl Into<String>,
        wait_ms: i64,
    ) -> Result<ObserveResult, CallError<T::Error>> {
        use wire::Leases;
        wire::LeasesClient::new(&self.transport).observe(cursor.into(), wait_ms)
    }
    /// Records the bound caller's answer to one yield request. yielded is
    /// confirmed against the instrument before the asker is told (RES-L3).
    pub fn answer(
        &self,
        request: impl Into<String>,
        answer: YieldAnswer,
        reason: impl Into<String>,
    ) -> Result<AnswerCallResult, CallError<T::Error>> {
        use wire::Leases;
        wire::LeasesClient::new(&self.transport).answer(request.into(), answer, reason.into())
    }
}

#[cfg(test)]
mod tests;
