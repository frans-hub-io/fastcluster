//! The sign of life for the operator, which deletes no idle cluster while the console is away.

use std::time::Duration;

use chrono::{DateTime, Utc};
use k8s_openapi::api::coordination::v1::{Lease, LeaseSpec};
use k8s_openapi::apimachinery::pkg::apis::meta::v1::MicroTime;
use k8s_openapi::jiff::Timestamp;
use kube::api::{Api, PostParams};
use tokio::time::MissedTickBehavior;

use crate::app::AppState;

pub const NAME: &str = "fastcluster-console";
const EVERY: Duration = Duration::from_secs(30);
const CALL_TIMEOUT: Duration = Duration::from_secs(10);
/// After a longer gap the operator starts every notice period again.
const GAP: Duration = Duration::from_secs(180);

/// Every replica renews the same Lease. `acquireTime` says since when at least one of them has been there without a gap, so
/// it changes only after one, also when the same process comes back.
fn renewed(spec: Option<LeaseSpec>, now: DateTime<Utc>) -> Option<LeaseSpec> {
    let time = |t: DateTime<Utc>| Timestamp::from_microsecond(t.timestamp_micros()).ok();
    let now = time(now)?;
    let mut spec = spec.unwrap_or_default();
    let distance = |t: &MicroTime| now.as_microsecond().abs_diff(t.0.as_microsecond());
    let near = |t: &MicroTime| u128::from(distance(t)) <= GAP.as_micros();
    let gap = match (&spec.renew_time, &spec.acquire_time) {
        (Some(last), Some(since)) => !near(last) || (since.0 > now && !near(since)),
        _ => true,
    };
    if gap {
        spec.acquire_time = Some(MicroTime(now));
    }
    spec.renew_time = Some(MicroTime(now));
    spec.holder_identity = Some(NAME.into());
    spec.lease_duration_seconds = Some(GAP.as_secs() as i32);
    Some(spec)
}

/// Renews the Lease once. When another replica was faster, that one has done the same.
pub async fn renew(api: &Api<Lease>, name: &str, now: DateTime<Utc>) -> kube::Result<()> {
    let mut lease = api.get(name).await?;
    lease.spec = renewed(lease.spec.take(), now);
    match api.replace(name, &PostParams::default(), &lease).await {
        Err(kube::Error::Api(e)) if e.code == 409 => Ok(()),
        other => other.map(|_| ()),
    }
}

/// Only a console that can do its work is alive.
pub async fn keep(s: AppState) {
    let api: Api<Lease> = Api::default_namespaced(s.clusters.client());
    let mut tick = tokio::time::interval(EVERY);
    tick.set_missed_tick_behavior(MissedTickBehavior::Delay);
    let mut failing = false;
    loop {
        tokio::select! {
            _ = s.stop.cancelled() => return,
            _ = tick.tick() => {}
        }
        if !s.ready().await {
            continue;
        }
        let done = tokio::time::timeout(CALL_TIMEOUT, renew(&api, NAME, Utc::now())).await;
        let failed = !matches!(done, Ok(Ok(())));
        if failed && !failing {
            tracing::warn!(
                "renewing the Lease of the console failed; no idle cluster ends until it works again"
            );
        }
        failing = failed;
        metrics::gauge!("fastcluster_console_lease_renewed").set(if failed { 0.0 } else { 1.0 });
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_new_acquire_time_comes_after_a_gap_and_only_then() {
        let start = Utc::now();
        let at = |seconds: i64| start + chrono::Duration::seconds(seconds);
        let since = |spec: &LeaseSpec| {
            let t = spec.acquire_time.as_ref().unwrap().0.as_microsecond();
            t - start.timestamp_micros()
        };
        let mut spec = renewed(None, at(0)).unwrap();
        for seconds in [30, 60, 239] {
            spec = renewed(Some(spec), at(seconds)).unwrap();
            assert_eq!(since(&spec), 0, "{seconds}");
            let last = spec.renew_time.as_ref().unwrap().0.as_microsecond();
            assert_eq!(last, at(seconds).timestamp_micros());
        }
        let back = at(239 + 181);
        spec = renewed(Some(spec), back).unwrap();
        assert_eq!(since(&spec), 420_000_000, "the same process after a gap");
        spec = renewed(Some(spec), at(450)).unwrap();
        assert_eq!(since(&spec), 420_000_000);

        let mut future = spec.clone();
        future.renew_time = Some(MicroTime(
            Timestamp::from_second(at(9000).timestamp()).unwrap(),
        ));
        assert_eq!(since(&renewed(Some(future), at(460)).unwrap()), 460_000_000);
        spec.renew_time = None;
        assert_eq!(since(&renewed(Some(spec), at(470)).unwrap()), 470_000_000);
    }
}
