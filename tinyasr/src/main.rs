//! Keeps a TinyASR model in memory and transcribes WAV files on request.
//!
//! A separate process because TinyASR is GPL while recognizer is MIT.
//!
//! Usage: tinyasr-helper <model.tzf> <silero_vad.onnx> <language> [threads] [beam]
//!
//! Prints `READY` once the model is loaded. Then every stdin line is a path to a
//! 16-bit PCM WAV file, answered by one line: `OK <text>` or `ERR <reason>`.
//! Exits when stdin closes, so it never outlives recognizer.

use std::f64::consts::PI;
use std::io::{self, BufRead, Write};

use tinyasr::{DEFAULT_BEAM, Models, SAMPLE_RATE, Transcription};

/// Silence added around a take, in seconds. Push-to-talk recordings start and end
/// right at the speech, and without it the engine drops short phrases entirely.
const LEAD_IN: f32 = 0.5;
const LEAD_OUT: f32 = 1.0;

fn main() {
    let args: Vec<String> = std::env::args().collect();
    if args.len() < 4 {
        eprintln!("usage: tinyasr-helper <model.tzf> <silero_vad.onnx> <language> [threads] [beam]");
        std::process::exit(2);
    }
    let number = |i: usize, default: usize| args.get(i).and_then(|v| v.parse().ok()).unwrap_or(default);

    let mut models = match Models::load_file(&args[1], &args[2]) {
        Ok(models) => models,
        Err(e) => fail(e),
    };
    models.set_threads(number(4, 1));
    let (lang, beam) = (&args[3], number(5, DEFAULT_BEAM));

    // Report an unsupported language at startup rather than on the first take
    if let Err(e) = Transcription::new(&models, lang, beam) {
        fail(&e);
    }
    reply("READY");

    for line in io::stdin().lock().lines() {
        let Ok(path) = line else { break };
        match transcribe(&models, lang, beam, &path) {
            Ok(text) => reply(&format!("OK {text}")),
            Err(e) => reply(&format!("ERR {}", one_line(&e))),
        }
    }
}

fn fail(reason: &str) -> ! {
    reply(&format!("ERR {}", one_line(reason)));
    std::process::exit(1);
}

fn reply(line: &str) {
    let mut out = io::stdout().lock();
    if writeln!(out, "{line}").and_then(|_| out.flush()).is_err() {
        std::process::exit(1); // recognizer is gone
    }
}

fn one_line(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn transcribe(models: &Models, lang: &str, beam: usize, path: &str) -> Result<String, String> {
    let wav = std::fs::read(path).map_err(|e| format!("cannot read {path}: {e}"))?;
    let (samples, rate) = parse_wav(&wav)?;

    let mut job = Transcription::new(models, lang, beam)?;
    job.push(&silence(LEAD_IN));
    job.push(&resample(&samples, rate));
    job.push(&silence(LEAD_OUT));
    job.finish();

    let mut text = String::new();
    for word in job.flatten() {
        if !word.join && !text.is_empty() {
            text.push(' ');
        }
        text.push_str(&word.text);
    }
    Ok(one_line(&text))
}

/// Barely audible noise (+-3 of 32768): after pure digital zeros the engine still
/// misses some of the short phrases.
fn silence(seconds: f32) -> Vec<f32> {
    let mut seed: u32 = 1;
    (0..(seconds * SAMPLE_RATE as f32) as usize)
        .map(|_| {
            seed = seed.wrapping_mul(1664525).wrapping_add(1013904223);
            ((seed >> 16) % 7) as f32 / 32768.0 - 3.0 / 32768.0
        })
        .collect()
}

/// Returns mono samples in [-1, 1] and the sample rate of a 16-bit PCM WAV file.
fn parse_wav(wav: &[u8]) -> Result<(Vec<f32>, u32), String> {
    if wav.len() < 12 || &wav[..4] != b"RIFF" || &wav[8..12] != b"WAVE" {
        return Err("not a WAV file".into());
    }
    let u16_at = |i: usize| u16::from_le_bytes([wav[i], wav[i + 1]]);
    let u32_at = |i: usize| u32::from_le_bytes([wav[i], wav[i + 1], wav[i + 2], wav[i + 3]]);

    let mut format = None;
    let mut pos = 12;
    while pos + 8 <= wav.len() {
        let body = pos + 8;
        let end = body.saturating_add(u32_at(pos + 4) as usize).min(wav.len());
        match &wav[pos..pos + 4] {
            b"fmt " if end - body >= 16 => {
                format = Some((u16_at(body), u16_at(body + 2) as usize, u32_at(body + 4), u16_at(body + 14)));
            }
            b"data" => {
                let (codec, channels, rate, bits) = format.ok_or("WAV data before its format")?;
                if codec != 1 || bits != 16 || channels == 0 || rate == 0 {
                    return Err(format!("unsupported WAV: codec {codec}, {bits} bits, {channels} channels, {rate} Hz"));
                }
                let samples = wav[body..end]
                    .chunks_exact(2 * channels)
                    .map(|frame| {
                        let sum: i32 = frame.chunks_exact(2).map(|s| i16::from_le_bytes([s[0], s[1]]) as i32).sum();
                        sum as f32 / (channels as f32 * 32768.0)
                    })
                    .collect();
                return Ok((samples, rate));
            }
            _ => {}
        }
        pos = end + (end - body) % 2; // chunks are padded to an even size
    }
    Err("WAV file has no data".into())
}

/// Converts to the model's sample rate with a windowed-sinc low-pass filter, so
/// that nothing above the new Nyquist frequency folds back into the speech band.
fn resample(input: &[f32], rate: u32) -> Vec<f32> {
    if rate == SAMPLE_RATE || input.is_empty() {
        return input.to_vec();
    }
    const ZERO_CROSSINGS: f64 = 24.0;
    const ROLLOFF: f64 = 0.95;

    let divisor = gcd(rate, SAMPLE_RATE);
    let (up, down) = ((SAMPLE_RATE / divisor) as usize, (rate / divisor) as usize);
    let cutoff = ROLLOFF * (SAMPLE_RATE as f64 / rate as f64).min(1.0);
    let half = (ZERO_CROSSINGS / cutoff).ceil() as isize;

    // One filter per fractional position an output sample can have between inputs
    let filters: Vec<Vec<f32>> = (0..up)
        .map(|phase| {
            let taps: Vec<f64> = (-half..=half)
                .map(|k| {
                    let x = k as f64 - phase as f64 / up as f64;
                    let sinc = if x == 0.0 { 1.0 } else { (PI * cutoff * x).sin() / (PI * cutoff * x) };
                    let edge = x / (half + 1) as f64;
                    sinc * (0.5 + 0.5 * (PI * edge).cos())
                })
                .collect();
            let gain: f64 = taps.iter().sum();
            taps.iter().map(|t| (t / gain) as f32).collect()
        })
        .collect();

    (0..input.len() * up / down)
        .map(|n| {
            let (center, phase) = ((n * down / up) as isize, n * down % up);
            let first = center - half;
            filters[phase]
                .iter()
                .enumerate()
                .map(|(k, tap)| usize::try_from(first + k as isize).ok().and_then(|i| input.get(i)).map_or(0.0, |s| s * tap))
                .sum()
        })
        .collect()
}

fn gcd(a: u32, b: u32) -> u32 {
    if b == 0 { a } else { gcd(b, a % b) }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn rms_of_tone(frequency: f64, rate: u32) -> f32 {
        let tone: Vec<f32> = (0..rate).map(|n| (2.0 * PI * frequency * n as f64 / rate as f64).sin() as f32).collect();
        let out = resample(&tone, rate);
        assert_eq!(out.len(), SAMPLE_RATE as usize);
        let middle = &out[1000..15000];
        (middle.iter().map(|s| s * s).sum::<f32>() / middle.len() as f32).sqrt()
    }

    #[test]
    fn resampling_keeps_speech_and_removes_aliases() {
        for rate in [44100, 48000] {
            assert!((rms_of_tone(1000.0, rate) - 0.7071).abs() < 0.01);
            assert!(rms_of_tone(10000.0, rate) < 0.002);
        }
    }

    #[test]
    fn broken_wav_is_an_error() {
        assert!(parse_wav(b"").is_err());
        assert!(parse_wav(b"RIFF\0\0\0\0WAVEdata\xff\xff\xff\xff").is_err());
        assert!(parse_wav(b"RIFF\0\0\0\0WAVEfmt \x10\0\0\0").is_err());
    }
}
