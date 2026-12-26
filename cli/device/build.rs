use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../..", "controlplane/ynfb/v1/devices.fbs")
        .serialize(&[
            "controlplane.ynfb.v1.ListDevicesResponse",
            "devices.plain.controlplane.plainfb.v1.ShowDevicePlainResponse",
            "devices.vlan.controlplane.vlanfb.v1.ShowDeviceVlanResponse",
            "devices.vxlan.controlplane.vxlanfb.v1.GetDeviceVxlanResponse",
        ])
        .compile()
}
