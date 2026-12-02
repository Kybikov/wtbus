-- Each physical layout is operator supplied. Existing reservations pin a trip snapshot.
CREATE TABLE vehicle_seat_layouts (
 vehicle_id uuid PRIMARY KEY REFERENCES vehicles(id) ON DELETE CASCADE,
 tenant_id uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
 enabled boolean NOT NULL DEFAULT false, currency text NOT NULL CHECK(currency IN ('UAH','EUR','PLN','USD')),
 seats jsonb NOT NULL DEFAULT '[]', updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE trip_seat_inventory (
 trip_id uuid NOT NULL REFERENCES trips(id) ON DELETE CASCADE,
 seat_id text NOT NULL, label text NOT NULL, row_index int NOT NULL, column_index int NOT NULL,
 kind text NOT NULL, surcharge_minor bigint NOT NULL CHECK(surcharge_minor>=0), blocked boolean NOT NULL,
 currency text NOT NULL, vehicle_id uuid NOT NULL, PRIMARY KEY(trip_id,seat_id)
);
CREATE TABLE booking_seat_assignments (
 booking_id uuid NOT NULL REFERENCES bookings(id) ON DELETE CASCADE,
 trip_id uuid NOT NULL, seat_id text NOT NULL,
 leg_from int NOT NULL, leg_to int NOT NULL CHECK(leg_to>leg_from),
 PRIMARY KEY(booking_id,seat_id),
 EXCLUDE USING gist(trip_id WITH =,seat_id WITH =,int4range(leg_from,leg_to,'[)') WITH &&),
 FOREIGN KEY(trip_id,seat_id) REFERENCES trip_seat_inventory(trip_id,seat_id) ON DELETE CASCADE
);
CREATE FUNCTION refresh_trip_seats(target uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE trip trips%ROWTYPE; booking bookings%ROWTYPE; seat text; required int; requested jsonb;
BEGIN
 SELECT * INTO trip FROM trips WHERE id=target FOR UPDATE;
 IF NOT FOUND THEN RETURN; END IF;
 IF NOT EXISTS(SELECT 1 FROM trip_seat_inventory WHERE trip_id=target) THEN
  INSERT INTO trip_seat_inventory(trip_id,seat_id,label,row_index,column_index,kind,surcharge_minor,blocked,currency,vehicle_id)
  SELECT target,s->>'id',s->>'label',(s->>'row')::int,(s->>'column')::int,s->>'kind',(s->>'surchargeMinor')::bigint,COALESCE((s->>'blocked')::boolean,false),l.currency,l.vehicle_id
  FROM vehicle_seat_layouts l CROSS JOIN LATERAL jsonb_array_elements(l.seats) s
  WHERE l.vehicle_id=trip.vehicle_id AND l.tenant_id=trip.tenant_id AND l.enabled;
 END IF;
 IF NOT EXISTS(SELECT 1 FROM trip_seat_inventory WHERE trip_id=target) THEN RETURN; END IF;
 IF trip_occupied_seats(trip)>trip.capacity THEN RAISE EXCEPTION 'Trip capacity exceeded' USING ERRCODE='23514'; END IF;
 DELETE FROM booking_seat_assignments a USING bookings b WHERE a.booking_id=b.id AND a.trip_id=target AND
 (b.trip_id<>target OR a.leg_from<>COALESCE(b.segment_from,0) OR a.leg_to<>COALESCE(b.segment_to,32767) OR NOT (workflow_status_phase(b.tenant_id,'bookings',b.status) IN ('pending','confirmed') OR (workflow_status_phase(b.tenant_id,'bookings',b.status)='awaiting_payment' AND b.payment_hold_expires_at>now())));
 FOR booking IN SELECT * FROM bookings b WHERE b.trip_id=target AND (workflow_status_phase(b.tenant_id,'bookings',b.status) IN ('pending','confirmed') OR (workflow_status_phase(b.tenant_id,'bookings',b.status)='awaiting_payment' AND b.payment_hold_expires_at>now())) ORDER BY b.created_at,b.id LOOP
  requested := booking.custom_data->'seat_ids';
  IF requested IS NOT NULL AND jsonb_typeof(requested)='array' AND jsonb_array_length(requested)>0 THEN
   IF jsonb_array_length(requested)<>booking.seats OR (SELECT count(DISTINCT value) FROM jsonb_array_elements_text(requested))<>booking.seats THEN RAISE EXCEPTION 'Invalid seat selection' USING ERRCODE='23514'; END IF;
   DELETE FROM booking_seat_assignments WHERE booking_id=booking.id AND seat_id NOT IN (SELECT jsonb_array_elements_text(requested));
   FOR seat IN SELECT jsonb_array_elements_text(requested) LOOP
    IF NOT EXISTS(SELECT 1 FROM trip_seat_inventory i WHERE i.trip_id=target AND i.seat_id=seat AND NOT i.blocked) THEN RAISE EXCEPTION 'Seat unavailable' USING ERRCODE='23514'; END IF;
    INSERT INTO booking_seat_assignments VALUES(booking.id,target,seat,COALESCE(booking.segment_from,0),COALESCE(booking.segment_to,32767)) ON CONFLICT(booking_id,seat_id) DO NOTHING;
   END LOOP;
  ELSE
   DELETE FROM booking_seat_assignments WHERE booking_id=booking.id AND seat_id IN (SELECT seat_id FROM booking_seat_assignments WHERE booking_id=booking.id ORDER BY seat_id OFFSET booking.seats);
   SELECT booking.seats-count(*) INTO required FROM booking_seat_assignments WHERE booking_id=booking.id;
   INSERT INTO booking_seat_assignments SELECT booking.id,target,i.seat_id,COALESCE(booking.segment_from,0),COALESCE(booking.segment_to,32767) FROM trip_seat_inventory i
    WHERE i.trip_id=target AND NOT i.blocked AND NOT EXISTS(SELECT 1 FROM booking_seat_assignments a WHERE a.trip_id=target AND a.seat_id=i.seat_id AND a.leg_from<COALESCE(booking.segment_to,32767) AND a.leg_to>COALESCE(booking.segment_from,0))
    ORDER BY i.surcharge_minor,i.row_index,i.column_index LIMIT required;
   IF (SELECT count(*) FROM booking_seat_assignments WHERE booking_id=booking.id)<>booking.seats THEN RAISE EXCEPTION 'Not enough configured seats' USING ERRCODE='23514'; END IF;
  END IF;
 END LOOP;
END $$;
CREATE FUNCTION sync_booking_seats() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND OLD.trip_id<>NEW.trip_id THEN
  DELETE FROM booking_seat_assignments WHERE booking_id=NEW.id;
  PERFORM refresh_trip_seats(OLD.trip_id);
 END IF;
 PERFORM refresh_trip_seats(NEW.trip_id); RETURN NEW;
END $$;
CREATE TRIGGER booking_seats_sync AFTER INSERT OR UPDATE OF trip_id,status,seats,custom_data,payment_hold_expires_at,segment_from,segment_to ON bookings FOR EACH ROW EXECUTE FUNCTION sync_booking_seats();
CREATE FUNCTION protect_trip_seats() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF (NEW.vehicle_id IS DISTINCT FROM OLD.vehicle_id OR NEW.capacity<>OLD.capacity OR NEW.currency<>OLD.currency OR NEW.itinerary->'stops' IS DISTINCT FROM OLD.itinerary->'stops') AND EXISTS(SELECT 1 FROM booking_seat_assignments WHERE trip_id=OLD.id) THEN
 RAISE EXCEPTION 'Seat reservations exist; reassign passengers before changing vehicle or capacity' USING ERRCODE='23514';
 END IF;
 IF NEW.vehicle_id IS DISTINCT FROM OLD.vehicle_id THEN DELETE FROM trip_seat_inventory WHERE trip_id=OLD.id; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER trip_seats_protect BEFORE UPDATE OF vehicle_id,capacity,currency,itinerary ON trips FOR EACH ROW EXECUTE FUNCTION protect_trip_seats();
CREATE TABLE passenger_accounts (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),tenant_id uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
 email text NOT NULL,name text NOT NULL,password_hash text NOT NULL,created_at timestamptz NOT NULL DEFAULT now(),UNIQUE(tenant_id,email)
);
CREATE TABLE passenger_sessions (
 token_hash bytea PRIMARY KEY,account_id uuid NOT NULL REFERENCES passenger_accounts(id) ON DELETE CASCADE,
 expires_at timestamptz NOT NULL
);
CREATE TABLE passenger_booking_claims (
 booking_id uuid PRIMARY KEY REFERENCES bookings(id) ON DELETE CASCADE,
 claim_token text NOT NULL, account_id uuid REFERENCES passenger_accounts(id) ON DELETE SET NULL,
 claimed_at timestamptz, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX passenger_claim_account ON passenger_booking_claims(account_id);
ALTER TABLE individual_transfer_requests ALTER COLUMN passenger_birth_date DROP NOT NULL;
CREATE TABLE public_transfer_requests (
 tenant_id uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,request_key text NOT NULL,
 request_hash bytea NOT NULL,request_id uuid NOT NULL REFERENCES individual_transfer_requests(id) ON DELETE CASCADE,
 PRIMARY KEY(tenant_id,request_key)
);
