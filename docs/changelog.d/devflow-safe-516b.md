- Security fix for Wait. Only the requesting agent in the same workspace
  can read a run through Wait. Other and unknown IDs both return `not found`.
- Checks that change the checkout no longer supply reusable passes, even
  if a retry restores the files.
- Close on the target branch points to the registered folder. When the
  creator rule blocks a named Land, the refusal lists active agents and
  their creators.
- The Inbox link to review a workspace’s scripts stays in the app.
