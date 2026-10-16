Meshly - community compute
==========================

1. Unzip this whole folder somewhere (for example Documents\Meshly).
   Keep Meshly.exe, meshly.json and the "agent" folder together.

2. Double-click Meshly.exe.
   - "Run code": run a command on the community's laptops and get the result.
   - "Pool": see every laptop in the community.

3. To share this laptop too, open "This laptop":
   - If Meshly says WSL is missing: open PowerShell as administrator, run
         wsl --install -d Ubuntu
     restart the PC, open "Ubuntu" from the Start menu once to finish its setup,
     then open Meshly again.
   - Click "Set up this laptop". Meshly installs its agent and the Podman
     container runtime inside Ubuntu and joins the community (a minute or two).
   - After that you can pause sharing or change how much CPU and memory you
     share at any time. Your own programs always come first.

Notes
- Shared work runs inside containers in WSL, with CPU and memory limits, and is
  stopped as soon as you need the memory.
- Only share with people you trust: this is a student project (MVP), not a
  hardened sandbox.
- If Meshly shows "Coordinator unreachable", the coordinator's address may have
  changed. Ask for the new address and enter it under Settings.
