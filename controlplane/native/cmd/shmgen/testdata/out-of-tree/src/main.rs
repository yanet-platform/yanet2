//! Retains the complete configuration graph in target DWARF.

use core::{hint::black_box, ptr};

use layout_example::{Action, Config, Limits, Route};

type LayoutRoots = (Config, Route, Action, Limits);

fn main() {
    black_box(ptr::null::<LayoutRoots>());
    if std::env::args().any(|argument| argument == "--facts") {
        println!("{}", layout_example::facts());
    }
}
