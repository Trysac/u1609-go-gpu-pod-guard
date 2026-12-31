# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Added go-gpu-pod-guard: rents a GPU for one command under spending/time limits, deletes it when the command ends, retries a failed deletion, and recovers after crashes via journal intents.
- Initial project structure from the factory utility template.
