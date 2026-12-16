//! A client for tupl, a relationship-based access control server: async
//! ([`Client`]) and, with the `blocking` feature, blocking
//! ([`blocking::Client`]), over the server's HTTP/JSON API.
//!
//! A check is allowed only when the server answers RESULT_HAS_PERMISSION.
//! Every request has a timeout that bounds the whole exchange. Reads are
//! retried on unavailable and aborted; writes only when nothing was written,
//! because a retry after a lost reply could undo a revoke made in between.
//! The API key is marked sensitive and never printed.

#![forbid(unsafe_code)]

mod client;
mod rfc3339;
mod types;
mod wire;

#[cfg(feature = "blocking")]
pub mod blocking;

pub use client::{Builder, Client};
pub use types::*;
