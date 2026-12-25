//! YAML and JSON configuration shared by update, show and the rule printer.

use core::{fmt::Display, str::FromStr};

use netip::{Ipv4Network, Ipv6Network};
use serde::{Deserialize, Deserializer, Serialize, Serializer, de};

use crate::fb::{ActionKind, RuleKind};

/// Rejects a missing or unspecified layer before opening a connection.
fn deserialize_rules<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Vec<Rule>, D::Error> {
    let rules = Vec::<Rule>::deserialize(deserializer)?;
    if let Some(idx) = rules.iter().position(|rule| rule.kind == RuleKind::Unspecified) {
        return Err(de::Error::custom(format!(
            "rules[{idx}] requires an explicit L2, L3 or L4 kind"
        )));
    }
    for (idx, rule) in rules.iter().enumerate() {
        let ip = !rule.proto_ranges.is_empty() || rule.fragment.is_some();
        let transport =
            !rule.transports.is_empty() || !rule.src_port_ranges.is_empty() || !rule.dst_port_ranges.is_empty();
        let networks = !rule.sources4.is_empty()
            || !rule.destinations4.is_empty()
            || !rule.sources6.is_empty()
            || !rule.destinations6.is_empty();
        if (ip && rule.kind != RuleKind::L3)
            || (transport && rule.kind != RuleKind::L4)
            || (networks && rule.kind == RuleKind::L2)
            || rule.proto_ranges.iter().any(|r| r.from > r.to || r.to > 255)
            || rule.fragment.as_ref().is_some_and(|f| !(0..=2).contains(&f.kind))
        {
            return Err(de::Error::custom(format!("rules[{idx}] invalid layer conditions")));
        }
    }
    Ok(rules)
}

#[derive(Debug, Serialize, Deserialize)]
pub struct ACLConfig {
    #[serde(default)]
    pub name: String,
    #[serde(deserialize_with = "deserialize_rules")]
    pub rules: Vec<Rule>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub fwtable_name_v4: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub fwtable_name_v6: Option<String>,
}

#[derive(Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Rule {
    pub actions: Vec<Action>,
    pub counter: String,
    pub devices: Vec<Device>,
    pub sources4: Vec<Network<Ipv4Network>>,
    pub sources6: Vec<Network<Ipv6Network>>,
    pub destinations4: Vec<Network<Ipv4Network>>,
    pub destinations6: Vec<Network<Ipv6Network>>,
    pub proto_ranges: Vec<Span>,
    pub transports: Vec<Transport>,
    pub src_port_ranges: Vec<Span>,
    pub dst_port_ranges: Vec<Span>,
    pub fragment: Option<Fragment>,
    pub kind: RuleKind,
}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
pub struct Action {
    pub kind: ActionKind,
}

// A missing or null action must never silently become Pass. On output, keep
// unknown numbers visible so one future value cannot hide the entire list.
const ACTIONS: &[(ActionKind, &str)] = &[
    (ActionKind::Pass, "ACTION_KIND_PASS"),
    (ActionKind::Deny, "ACTION_KIND_DENY"),
    (ActionKind::Count, "ACTION_KIND_COUNT"),
    (ActionKind::CheckState, "ACTION_KIND_CHECK_STATE"),
    (ActionKind::CreateState, "ACTION_KIND_CREATE_STATE"),
    (ActionKind::Log, "ACTION_KIND_LOG"),
];

const LAYERS: &[(RuleKind, &str)] = &[
    (RuleKind::Unspecified, "RULE_KIND_UNSPECIFIED"),
    (RuleKind::L2, "RULE_KIND_L2"),
    (RuleKind::L3, "RULE_KIND_L3"),
    (RuleKind::L4, "RULE_KIND_L4"),
];

impl Serialize for ActionKind {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match ACTIONS.iter().find(|(kind, _)| kind == self) {
            Some((_, name)) => serializer.serialize_str(name),
            None => serializer.serialize_i32(self.0),
        }
    }
}

impl<'de> Deserialize<'de> for ActionKind {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let name = String::deserialize(deserializer)?;
        ACTIONS
            .iter()
            .find(|(_, key)| *key == name)
            .map(|(kind, _)| *kind)
            .ok_or_else(|| de::Error::custom(format!("unknown ActionKind name {name:?}")))
    }
}

impl Serialize for RuleKind {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match LAYERS.iter().find(|(kind, _)| kind == self) {
            Some((_, name)) => serializer.serialize_str(name),
            None => serializer.serialize_i32(self.0),
        }
    }
}

impl<'de> Deserialize<'de> for RuleKind {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let name = String::deserialize(deserializer)?;
        LAYERS
            .iter()
            .find(|(_, key)| *key == name)
            .map(|(kind, _)| *kind)
            .ok_or_else(|| de::Error::custom(format!("unknown RuleKind name {name:?}")))
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct Network<T>(pub T);

impl<T: Display> Serialize for Network<T> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&self.0)
    }
}

impl<'de, T> Deserialize<'de> for Network<T>
where
    T: FromStr,
    T::Err: Display,
{
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        String::deserialize(deserializer)?
            .parse()
            .map(Self)
            .map_err(de::Error::custom)
    }
}

fn null_as_default<'de, T, D>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Device {
    #[serde(deserialize_with = "null_as_default")]
    pub name: String,
}

#[derive(Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Span {
    #[serde(deserialize_with = "null_as_default")]
    pub from: u32,
    #[serde(deserialize_with = "null_as_default")]
    pub to: u32,
}

#[derive(Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Fragment {
    #[serde(deserialize_with = "null_as_default")]
    pub kind: i32,
}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
#[serde(untagged, deny_unknown_fields)]
pub enum Transport {
    Tcp { tcp: Tcp },
    Udp { udp: Udp },
    Icmp { icmp: Icmp },
    Icmpv6 { icmpv6: Icmp },
}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Tcp {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub fin: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub syn: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub rst: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub psh: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ack: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub urg: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ece: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cwr: Option<bool>,
}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Udp {}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Icmp {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub types: Option<IcmpTypes>,
}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct IcmpTypes {
    #[serde(default, deserialize_with = "icmp_values")]
    pub values: Vec<u32>,
}

fn icmp_values<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Vec<u32>, D::Error> {
    let values = Vec::<u32>::deserialize(deserializer)?;
    if values.iter().any(|&value| value > 255) {
        return Err(de::Error::custom("ICMP type outside 0..255"));
    }
    Ok(values)
}
