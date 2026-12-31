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

/// Characters that nobody sees, and those that change the direction or the lines of the text around them.
fn hidden(c: char) -> bool {
    c.is_control()
        || matches!(c,
            '\u{ad}' | '\u{34f}' | '\u{61c}' | '\u{115f}'..='\u{1160}' | '\u{17b4}'..='\u{17b5}' | '\u{180b}'..='\u{180f}'
            | '\u{200b}'..='\u{200f}' | '\u{2028}'..='\u{202e}' | '\u{2060}'..='\u{206f}' | '\u{2800}' | '\u{3164}'
            | '\u{fe00}'..='\u{fe0f}' | '\u{feff}' | '\u{ffa0}' | '\u{fff0}'..='\u{fffb}' | '\u{1bca0}'..='\u{1bca3}'
            | '\u{1d173}'..='\u{1d17a}' | '\u{e0000}'..='\u{e0fff}')
}

/// Text from the network with only what a person can see.
pub fn plain(text: &str) -> impl Iterator<Item = char> {
    text.chars().filter(|c| !hidden(*c))
}

/// The same for a terminal, and not too much of it.
pub fn clean(text: &str) -> String {
    plain(text).take(300).collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn text_from_the_network_hides_nothing() {
        for c in [
            '\u{1b}',
            '\u{9b}',
            '\u{ad}',
            '\u{61c}',
            '\u{200b}',
            '\u{200d}',
            '\u{200e}',
            '\u{2028}',
            '\u{202e}',
            '\u{2060}',
            '\u{2064}',
            '\u{2069}',
            '\u{206f}',
            '\u{3164}',
            '\u{fe0f}',
            '\u{feff}',
            '\u{fffb}',
            '\u{e0041}',
            '\u{e0100}',
        ] {
            assert_eq!(clean(&format!("a{c}b")), "ab", "{:x}", c as u32);
        }
        for text in ["Команда №1 – ok", "équipe 日本", "a b"] {
            assert_eq!(clean(text), text);
        }
        assert_eq!(clean(&"a".repeat(400)).len(), 300);
    }
}
