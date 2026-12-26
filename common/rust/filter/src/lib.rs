//! Rule documents shared by the Forward and Mirror CLIs.

use core::{fmt::Display, str::FromStr};

use netip::{Ipv4Network, Ipv6Network};
use serde::{Deserialize, Deserializer, de};

fn null_as_default<'de, T, D>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Config {
    #[serde(deserialize_with = "null_as_default")]
    pub name: String,
    #[serde(deserialize_with = "null_as_default")]
    pub rules: Vec<Rule>,
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Rule {
    pub action: Option<Action>,
    #[serde(deserialize_with = "null_as_default")]
    pub devices: Vec<Device>,
    #[serde(deserialize_with = "null_as_default")]
    pub vlan_ranges: Vec<VlanRange>,
    #[serde(deserialize_with = "null_as_default")]
    pub sources4: Vec<Network<Ipv4Network>>,
    #[serde(deserialize_with = "null_as_default")]
    pub sources6: Vec<Network<Ipv6Network>>,
    #[serde(deserialize_with = "null_as_default")]
    pub destinations4: Vec<Network<Ipv4Network>>,
    #[serde(deserialize_with = "null_as_default")]
    pub destinations6: Vec<Network<Ipv6Network>>,
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Action {
    #[serde(deserialize_with = "null_as_default")]
    pub target: String,
    #[serde(deserialize_with = "null_as_default")]
    pub mode: Mode,
    #[serde(deserialize_with = "null_as_default")]
    pub counter: String,
}

#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub enum Mode {
    #[default]
    None,
    In,
    Out,
}

impl<'de> Deserialize<'de> for Mode {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum Value {
            Number(i32),
            Name(String),
        }
        match Value::deserialize(deserializer)? {
            Value::Number(0) => Ok(Self::None),
            Value::Number(1) => Ok(Self::In),
            Value::Number(2) => Ok(Self::Out),
            Value::Number(value) => Err(de::Error::custom(format!("unknown mode {value}"))),
            Value::Name(name) if name.eq_ignore_ascii_case("NONE") => Ok(Self::None),
            Value::Name(name) if name.eq_ignore_ascii_case("IN") => Ok(Self::In),
            Value::Name(name) if name.eq_ignore_ascii_case("OUT") => Ok(Self::Out),
            Value::Name(name) => Err(de::Error::custom(format!("unknown mode {name:?}"))),
        }
    }
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Device {
    #[serde(deserialize_with = "null_as_default")]
    pub name: String,
}

#[derive(Debug, Default, Copy, Clone, PartialEq, Eq, Deserialize)]
#[serde(default)]
pub struct VlanRange {
    #[serde(deserialize_with = "null_as_default")]
    pub from: u32,
    #[serde(deserialize_with = "null_as_default")]
    pub to: u32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Network<T>(pub T);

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

#[cfg(test)]
mod tests {
    use core::assert_matches;

    use super::*;

    #[test]
    fn test_undeclared_modes_are_rejected() {
        for value in ["BOGUS", "99", "-1", "4294967296"] {
            let input = format!("mode: {value}");
            assert_matches!(serde_yaml::from_str::<Action>(&input), Err(_));
        }
    }

    #[test]
    fn test_null_fields_default_and_unknown_keys_are_ignored() {
        let config: Config = serde_yaml::from_str(
            r#"
name: null
future: null
rules:
  - action: {target: null, mode: null, counter: null}
    devices: [{name: null}]
    vlan_ranges: [{from: null, to: null}]
    sources4: null
    srcs: [future]
"#,
        )
        .unwrap();
        let rule = &config.rules[0];
        assert_eq!("", config.name);
        assert_eq!(Some(Action::default()), rule.action);
        assert_eq!(vec![Device::default()], rule.devices);
        assert_eq!(vec![VlanRange::default()], rule.vlan_ranges);
        assert!(rule.sources4.is_empty());
    }
}
