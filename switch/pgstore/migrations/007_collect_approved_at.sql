-- When an approval won (ADR-015 follow-up). A collect left APPROVED with no
-- payment behind it is found by this age. Rows approved before this column
-- existed have no time and are the oldest, so they are examined first.
ALTER TABLE collect ADD COLUMN approved_at timestamptz;
CREATE INDEX collect_approved ON collect (approved_at, id) WHERE state = 'APPROVED';
