-- Rollback must never discard passenger credentials, claims or seat reservations.
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM passenger_accounts) OR EXISTS(SELECT 1 FROM passenger_booking_claims) OR EXISTS(SELECT 1 FROM vehicle_seat_layouts) OR EXISTS(SELECT 1 FROM public_transfer_requests) OR EXISTS(SELECT 1 FROM individual_transfer_requests WHERE passenger_birth_date IS NULL) THEN
  RAISE EXCEPTION 'Passenger site data exists; migrate/export it before rollback';
 END IF;
END $$;
ALTER TABLE individual_transfer_requests ALTER COLUMN passenger_birth_date SET NOT NULL;
DROP TABLE public_transfer_requests;
DROP TABLE passenger_booking_claims;
DROP TABLE passenger_sessions;
DROP TABLE passenger_accounts;
DROP TRIGGER trip_seats_protect ON trips;
DROP FUNCTION protect_trip_seats();
DROP TRIGGER booking_seats_sync ON bookings;
DROP FUNCTION sync_booking_seats();
DROP FUNCTION refresh_trip_seats(uuid);
DROP TABLE booking_seat_assignments;
DROP TABLE trip_seat_inventory;
DROP TABLE vehicle_seat_layouts;
