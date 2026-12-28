Meshly - share your laptop
==========================

Meshly lets the community run apps on spare CPU and memory, and you earn
credits for every hour your laptop helps. Your own programs always come first.

1. Unzip this whole folder somewhere (for example Documents\Meshly).
   Keep Meshly.exe and the "agent" folder together.

2. Double-click Meshly.exe and sign up (or log in). Continue with Google or
   GitHub opens your browser: sign in there, and you come back to Meshly.

3. On "This laptop":
   - If Meshly says WSL is missing: open PowerShell as administrator, run
         wsl --install -d Ubuntu
     restart the PC, open "Ubuntu" from the Start menu once to finish its setup,
     then open Meshly again.
   - Choose how much to share: Light, Balanced (recommended), More, or
     Custom. Meshly shows what stays free for you and what it can earn.
   - Click "Share ...". Meshly installs its agent and the Podman container
     runtime inside Ubuntu and joins your laptop to your account, showing each
     step as it goes (a minute or two the first time). If a step fails, it
     says which one; open Details to see why, then press Try again.
   - After that you can pause sharing, or press Change to share more or less,
     at any time, and watch what Meshly uses in the live graphs.
   - "Running here" lists what the community runs on your laptop right now:
     sizes and usage only, not whose apps they are or what they contain.
   - A newer Meshly updates the agent in Ubuntu by itself, the next time it
     starts sharing ("Update the agent"): you don't set the laptop up again.
   - Meshly updates itself: it downloads a newer version in the background,
     checks it, and shows "Restart to update" at the top of the window (or
     puts it in place the next time it opens). Sharing keeps running while it
     restarts. Settings > Updates says which version you have.
   - While sharing, Meshly keeps Ubuntu running (Windows would otherwise stop
     it a few seconds after use, and the agent with it). Closing Meshly's
     window does not stop sharing: use "Pause sharing" for that.
   - After restarting Windows, open Meshly: it starts sharing again by itself.

4. "Earnings" shows your credits: one credit for every CPU core apps use on your
   laptop for an hour.

5. "Edorax labs" (optional): let learners on Edorax, DevWeekends' learning
   platform, use this laptop for their hands-on labs instead of apps. Each lab
   runs in its own small virtual machines that can't reach the internet, your
   network or your files, and you earn credits for every minute one runs.
   It needs virtualization inside WSL: Windows 11, virtualization switched on
   in the PC's firmware, and nestedVirtualization not turned off in your
   .wslconfig. If something is missing, the card says what.

Notes
- Shared apps run in containers inside WSL, with CPU and memory limits, at the
  lowest CPU priority, and are stopped as soon as you need the memory.
- If Meshly says another program is using 127.0.0.1:7070, an older agent
  (for example one installed with "meshly join", or "ccloud join" before) is still running in Ubuntu.
  The setup's Details show the command that turns it off.
- This is a student project (MVP), not a hardened sandbox: share with a
  community you trust.
