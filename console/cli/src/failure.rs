//! What goes wrong, in words for a person, and the exit code for a script.

pub const OTHER: u8 = 1;
pub const USAGE: u8 = 2;
pub const SIGN_IN: u8 = 3;
pub const FORBIDDEN: u8 = 4;
pub const NOT_FOUND: u8 = 5;
/// The same command may work a moment later.
pub const TRY_LATER: u8 = 6;
/// A limit or the name is in the way. The same command does not work until somebody changes something.
pub const REFUSED: u8 = 7;

#[derive(Debug)]
pub struct Failure {
    pub code: u8,
    pub message: String,
}

pub type Result<T> = std::result::Result<T, Failure>;

pub fn fail<T>(code: u8, message: impl Into<String>) -> Result<T> {
    Err(Failure {
        code,
        message: message.into(),
    })
}

/// Text from the network without control characters.
pub fn plain(text: &str) -> impl Iterator<Item = char> {
    text.chars()
        .filter(|c| !c.is_control() && !matches!(c, '\u{200e}'..='\u{200f}' | '\u{202a}'..='\u{202e}' | '\u{2066}'..='\u{2069}'))
}

/// The same for a terminal, and not too much of it.
pub fn clean(text: &str) -> String {
    plain(text).take(300).collect()
}
