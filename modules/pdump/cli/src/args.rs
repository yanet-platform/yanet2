use clap::Parser;
use clap_complete::engine::ArgValueCandidates;

#[derive(Debug, Clone, Parser)]
pub enum ModeCmd {
    /// List configs.
    List,
    /// Show a config.
    Show(ShowConfigCmd),
    /// Create a config or update only the supplied settings.
    Set(SetConfigCmd),
    /// Delete a config.
    Delete(DeleteCmd),
}

impl ModeCmd {
    pub(crate) fn action(&self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Show(..) => "show",
            Self::Set(..) => "set",
            Self::Delete(..) => "delete",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteCmd {
    /// Pdump config name to delete.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(crate::config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct ShowConfigCmd {
    /// Pdump config name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(crate::config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct SetConfigCmd {
    /// Pdump config name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(crate::config_candidates))]
    pub config_name: String,

    /// Filter represents a pcap-style filter expression.
    #[arg(long)]
    pub filter: Option<String>,

    /// Determine the packet list to capture packets from.
    #[command(flatten)]
    pub mode: Option<crate::dump_mode::Mode>,

    /// Snaplen is the maximum packet length to capture.
    #[arg(long = "snaplen", short_alias = 's')]
    pub snaplen: Option<u32>,

    /// Name of the pre-existing ring object to capture into. Required when
    /// the config is created; omit to keep the currently bound ring on an
    /// update.
    #[arg(long = "ring-name", add = ArgValueCandidates::new(crate::ring_candidates))]
    pub ring_name: Option<String>,

    /// Shared best-effort capture rate, 0..1,000,000 pps; zero is unlimited.
    ///
    /// Workers share burst max(32, ceil(rate/1000)); omit to preserve the rate.
    #[arg(long = "rate", short = 'r', value_parser = clap::value_parser!(u64).range(0..=1_000_000))]
    pub rate_pps: Option<u64>,
}
