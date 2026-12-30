# Voice Selection

This guide explains how decimal-niner chooses Piper voices for pilots and air traffic controllers, how it keeps voices consistent and varied, and how to configure multi-speaker voice models.

---

## Where Voices Come From

In your `config.yaml` (or via the Configuration UI), point `atc.voices.piper.voice_directory` to the folder containing your downloaded Piper voice models.

For each voice, keep both files together in that folder:

- The voice model file (`.onnx`)
- Its matching metadata file (`.onnx.json`)

### Keep Standard Piper Filenames

Keep the original Piper filenames (for example, `en_GB-vctk-medium.onnx` or `en_US-lessac-medium.onnx`). decimal-niner reads the **two-letter country code** from the filename — characters 4 and 5, such as `GB` from `en_GB-…` or `US` from `en_US-…` — to match voices to the right country.

If a voice file uses a non-standard name without a country code in that position, it will not be matched to a country properly.

---

## How Voices Are Matched

When a pilot or controller needs to speak, decimal-niner first determines the country they belong to:

- **Controllers:** Derived from the controller's airport or sector ICAO code (for example, `EGLL` maps to `GB`, `KJFK` maps to `US`).
- **Pilots:** Taken from the airline's country in `airlines.json`. If that isn't available, decimal-niner uses the departure airport (when departing) or arrival airport (when arriving), and finally falls back to `atc.airline_country_code_fallback` in `config.yaml`.

decimal-niner then picks a voice using the following order:

1. **Matching country:** Picks from voices installed for that country (for example, `GB` voices for a UK controller or British airline).
2. **Regional fallback:** Checks for a broader regional pool if no matching country voice is found. *(Installed voice files are currently grouped by country rather than by region, so in practice selection moves straight to the next step.)*
3. **All installed voices:** Picks from any available voice across your voice directory.

---

## Keeping Voices Consistent and Varied

- **Voices stick for the session:** Once assigned, a pilot keeps the same voice for their flight (tracked by callsign, or registration if there is no callsign). Each controller facility and role (for example, Tower vs. Ground at the same airport) also keeps its own voice.
- **No talking to yourself:** A pilot and the controller they are speaking with are always given different voices whenever more than one voice is available. With multi-speaker files, this can still be two different speakers from the same `.onnx` file. Only if there is a single usable voice in total will both share it.
- **Avoiding repeats:** Within a pool of candidate voices, decimal-niner picks randomly and prefers voices that are not currently assigned to any other active pilot or controller. When every voice in the pool is already busy, it reuses the voice that has been quiet the longest.
- **Automatic cleanup:**
  - When an aircraft shuts down, its pilot voice is released about 15 seconds later so the final transmission can finish cleanly.
  - Inactive or distant sessions are periodically cleared to free voices for new traffic (pilots more than 150 NM away or silent for 20 minutes; controllers more than 400 NM away or silent for 20 minutes).

---

## Configuring Multi-Speaker Voice Files

Some Piper models — such as `en_GB-vctk-medium.onnx` — are **multi-speaker** files that bundle many different voices inside a single `.onnx` file. Each speaker inside the file has a numeric **speaker ID** starting from `0`.

decimal-niner reads the speaker count (`num_speakers`) from the matching `.onnx.json` file automatically (defaulting to `1` if the metadata file is missing). Every speaker is treated as a separate person, so a single multi-speaker file can supply distinct voices for both controllers and pilots at the same time.

### Filtering Which Speakers Are Used

Multi-speaker models sometimes include speakers whose accent, quality, or tone you don't want to hear on the radio. You can restrict a model to an approved list of speaker IDs under `atc.voices.piper.speakers` in `config.yaml`:

```yaml
atc:
  voices:
    piper:
      application: "/path/to/piper"
      voice_directory: "/path/to/piper-voices"
      speakers:
        - voice_file: "en_GB-vctk-medium.onnx"
          ids:
            - 3
            - 7
            - 9
            - 13
            - 14
```

You can include as many entries as you like under `speakers` — one for each voice file you want to filter:

```yaml
      speakers:
        - voice_file: "en_GB-vctk-medium.onnx"
          ids: [3, 7, 9, 13, 14]
        - voice_file: "en_US-libritts_r-medium.onnx"
          ids: [0, 5, 12, 24]
```

> **Note:** Including `.onnx` in `voice_file` is optional (`en_GB-vctk-medium` and `en_GB-vctk-medium.onnx` are treated the same).

### Important: Omitting a File vs. Using `ids: []`

- **File not listed under `speakers` (or `speakers` omitted):** All speakers in that file are enabled. Other voice files in your `voice_directory` are never disabled just because you filtered one file.
- **File listed with specific `ids`:** Only the listed speaker IDs from that file are used.
- **File listed with an empty `ids: []` list:** **No** speakers from that file will be used. To allow all speakers in a file, remove its entry from `speakers` instead. The default `config.yaml` starts with `speakers: []` so all speakers in every installed voice file are enabled by default.

### Finding Speaker IDs

1. Open the model's matching `.onnx.json` file in a text editor.
2. Check `num_speakers` to see how many speakers the model contains (valid IDs run from `0` to `num_speakers - 1`).
3. If the file includes a `speaker_id_map` section, you can see the exact ID assigned to each speaker label.
4. To audition a specific voice before adding it, run Piper directly with the `--speaker <id>` option.

### Applying Changes

Changes to `config.yaml` are not hot-reloaded. Restart decimal-niner after editing `voice_directory` or `speakers`.

---

## Tips

- Installing more voices (or a multi-speaker model with more allowed IDs) for the regions you fly in most often reduces how frequently voices are reused at busy airports.
- You can manage `voice_directory` and `speakers` either by editing `config.yaml` directly or through the built-in Configuration UI.
- If a country has no installed voices — or all speakers for its files have been filtered out with `ids` — decimal-niner logs a warning and falls back to other voices in your directory.
