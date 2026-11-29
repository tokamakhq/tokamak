use crate::ui::style;

pub fn print_banner() {
    let banner = [
        "    ░▄██▄░",
        "  ▒██▀  ▀██▒   ▀█▀ █▀█ █▄▀ ▄▀█ █▀▄▀█ ▄▀█ █▄▀",
        "  ██▒ █▓█ ▒██   █  █▄█ █ █ █▀█ █ ▀ █ █▀█ █ █",
        "  ▒██▄  ▄██▒",
        "    ░▀██▀░",
    ];
    println!();
    for line in banner {
        println!("{}", style::cyan(line));
    }
    println!();
}

pub fn banner_text() -> String {
    let banner = [
        "    ░▄██▄░",
        "  ▒██▀  ▀██▒   ▀█▀ █▀█ █▄▀ ▄▀█ █▀▄▀█ ▄▀█ █▄▀",
        "  ██▒ █▓█ ▒██   █  █▄█ █ █ █▀█ █ ▀ █ █▀█ █ █",
        "  ▒██▄  ▄██▒",
        "    ░▀██▀░",
    ];
    let mut out = String::from("\n");
    for line in banner {
        out.push_str(&style::cyan(line));
        out.push('\n');
    }
    out
}
