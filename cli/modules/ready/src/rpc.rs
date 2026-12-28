//! Dynamic readiness calls and the observations retained across updates.

use flatbuffers::FlatBufferBuilder;
use serde::Serialize;
use ync::{
    client::Connection,
    errors::Error,
    rpc::{FlatRequest, FlatResponse},
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/readiness_client.rs"));
}

use self::wire::common::{commonfb::v_1::Timestamp, readinessfb::v_1 as fb};

type Response = FlatResponse<fb::ReadyResponse<'static>>;

pub async fn ready(connection: &Connection, service: &str, names: &[String]) -> Result<Vec<Scope>, Error> {
    let response = connection
        .invoke_unary("ready", service, "Ready", request(names))
        .await?;
    Ok(scopes(&response))
}

pub async fn watch(
    connection: &Connection,
    service: &str,
    names: &[String],
    mut on_message: impl FnMut(Vec<Scope>),
) -> Result<(), Error> {
    connection
        .invoke_server_stream("ready", service, "Watch", request(names), |response| {
            on_message(scopes(&response));
        })
        .await
}

fn request(names: &[String]) -> FlatRequest<fb::ReadyRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let scopes = names.iter().map(|name| builder.create_string(name)).collect::<Vec<_>>();
    let scopes = builder.create_vector(&scopes);
    let root = fb::ReadyRequest::create(&mut builder, &fb::ReadyRequestArgs { scopes: Some(scopes) });
    FlatRequest::finish(builder, root)
}

/// A snapshot outlives each individual gRPC response, including after
/// reconnecting to a service.
#[derive(Clone, Debug, Serialize)]
pub struct Scope {
    pub name: String,
    pub state: State,
    pub reasons: Vec<Reason>,
    pub observed_at: Option<SecondsNanos>,
    pub last_transition_time: Option<SecondsNanos>,
    pub expected_observation_interval: Option<SecondsNanos>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum State {
    Unspecified,
    Ready,
    Degraded,
    NotReady,
    Unknown,
}

impl From<fb::State> for State {
    fn from(state: fb::State) -> Self {
        match state {
            fb::State::STATE_READY => Self::Ready,
            fb::State::STATE_DEGRADED => Self::Degraded,
            fb::State::STATE_NOT_READY => Self::NotReady,
            fb::State::STATE_UNKNOWN => Self::Unknown,
            _ => Self::Unspecified,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Reason {
    pub code: String,
    pub message: String,
}

#[derive(Clone, Copy, Debug, Serialize)]
pub struct SecondsNanos {
    pub seconds: i64,
    pub nanos: i32,
}

impl From<&Timestamp> for SecondsNanos {
    fn from(value: &Timestamp) -> Self {
        Self {
            seconds: value.seconds(),
            nanos: value.nanos(),
        }
    }
}

impl From<&fb::Duration> for SecondsNanos {
    fn from(value: &fb::Duration) -> Self {
        Self {
            seconds: value.seconds(),
            nanos: value.nanos(),
        }
    }
}

fn scopes(response: &Response) -> Vec<Scope> {
    response
        .root()
        .scopes()
        .unwrap_or_default()
        .iter()
        .map(|scope| Scope {
            name: scope.name().unwrap_or_default().to_owned(),
            state: scope.state().into(),
            reasons: scope
                .reasons()
                .unwrap_or_default()
                .iter()
                .map(|reason| Reason {
                    code: reason.code().unwrap_or_default().to_owned(),
                    message: reason.message().unwrap_or_default().to_owned(),
                })
                .collect(),
            observed_at: scope.observed_at().map(Into::into),
            last_transition_time: scope.last_transition_time().map(Into::into),
            expected_observation_interval: scope.expected_observation_interval().map(Into::into),
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use serde_json::json;
    use tonic::Request;
    use ync::rpc::{Decode, Encode};

    use super::*;

    #[test]
    fn test_request_preserves_scope_filters() {
        for names in [
            vec![],
            vec!["rib".to_owned(), "fib:gw0:route0".to_owned(), "rib".to_owned()],
        ] {
            let bytes = FlatRequest::encode_request(Request::new(request(&names))).into_inner();
            let request = flatbuffers::root::<fb::ReadyRequest>(&bytes).unwrap();
            let filters = request.scopes().unwrap_or_default().iter().collect::<Vec<_>>();
            assert_eq!(names, filters);
        }
    }

    #[test]
    fn test_scopes_json_preserves_reasons_times_and_absent_heartbeat() {
        let mut builder = FlatBufferBuilder::new();
        let code = builder.create_string("SYNCING");
        let message = builder.create_string("waiting for routes");
        let reason = fb::Reason::create(
            &mut builder,
            &fb::ReasonArgs {
                code: Some(code),
                message: Some(message),
            },
        );
        let reasons = builder.create_vector(&[reason]);
        let name = builder.create_string("rib");
        let rib = fb::Scope::create(
            &mut builder,
            &fb::ScopeArgs {
                name: Some(name),
                state: fb::State::STATE_NOT_READY,
                reasons: Some(reasons),
                observed_at: Some(&Timestamp::new(1_700_000_001, 234)),
                last_transition_time: Some(&Timestamp::new(1_700_000_000, 567)),
                expected_observation_interval: Some(&fb::Duration::new(30, 123)),
            },
        );
        let gateway = fb::Scope::create(&mut builder, &fb::ScopeArgs::default());
        let vector = builder.create_vector(&[rib, gateway]);
        let root = fb::ReadyResponse::create(&mut builder, &fb::ReadyResponseArgs { scopes: Some(vector) });
        builder.finish_minimal(root);
        let response = Response::decode_message(builder.finished_data().to_vec().into()).unwrap();
        let scopes = scopes(&response);
        drop(response);

        assert_eq!(
            json!([{
                "name": "rib",
                "state": "not_ready",
                "reasons": [{"code": "SYNCING", "message": "waiting for routes"}],
                "observed_at": {"seconds": 1_700_000_001, "nanos": 234},
                "last_transition_time": {"seconds": 1_700_000_000, "nanos": 567},
                "expected_observation_interval": {"seconds": 30, "nanos": 123}
            }, {
                "name": "",
                "state": "unspecified",
                "reasons": [],
                "observed_at": null,
                "last_transition_time": null,
                "expected_observation_interval": null
            }]),
            serde_json::to_value(scopes).unwrap()
        );
    }
}
