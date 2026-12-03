package dev.zte.u30air;

import android.content.ContentValues;
import android.database.Cursor;
import android.database.sqlite.SQLiteDatabase;
import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.nio.charset.StandardCharsets;
import org.json.JSONObject;

/** Uses Android's SQLite build so the inbox and its FTS3 index update together. */
public final class WfcSmsStore {
    private static final String DATABASE = "/data/user/0/com.android.providers.telephony/databases/mmssms.db";
    private static final String CREATOR = "dev.zte.u30air.ims/";

    public static void main(String[] args) {
        if (android.os.Process.myUid() != 0) System.exit(1);
        try (BufferedReader input = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8))) {
            for (String line; (line = input.readLine()) != null; ) {
                String result = "failed";
                try {
                    if (line.length() <= 262144) {
                        result = store(new JSONObject(line));
                    }
                } catch (Exception failure) {
                    // Transaction failures are reported to the engine without SMS contents.
                }
                System.out.println(result);
                System.out.flush();
            }
        } catch (Exception failure) {
            System.exit(1);
        }
    }

    private static String store(JSONObject input) throws Exception {
        String id = input.getString("id");
        String address = input.getString("address");
        String body = input.getString("body");
        int subscription = input.getInt("subscription");
        boolean sent = input.optBoolean("sent");
        boolean report = input.optBoolean("report");
        int status = input.optInt("status", -1);
        long now = System.currentTimeMillis();
        long sentAt = input.optLong("date", 0);
        if (!id.matches("[a-f0-9]{64}") || subscription < 0 || !report && address.isEmpty() || address.length() > 128 ||
            address.indexOf('\0') >= 0 || body.indexOf('\0') >= 0 || body.length() > 40000 ||
            report && (!sent || status != 0 && status != 64)) {
            throw new IllegalArgumentException();
        }
        String creator = CREATOR + id;
        try (SQLiteDatabase database = SQLiteDatabase.openDatabase(DATABASE, null,
                SQLiteDatabase.OPEN_READWRITE | SQLiteDatabase.NO_LOCALIZED_COLLATORS)) {
            database.beginTransactionNonExclusive();
            try {
                long previous = find(database, "SELECT _id FROM sms WHERE creator=? AND sub_id=? AND type=?",
                    creator, Integer.toString(subscription), sent ? "2" : "1");
                if (report) {
                    if (previous == 0) throw new IllegalStateException();
                    database.execSQL("UPDATE sms SET status=? WHERE _id=?", new Object[]{status, previous});
                } else if (previous == 0) {
                    long thread = thread(database, address, now);
                    ContentValues message = new ContentValues();
                    message.put("thread_id", thread);
                    message.put("address", address);
                    message.put("body", body);
                    message.put("sub_id", subscription);
                    message.put("date", now);
                    message.put("date_sent", sentAt);
                    message.put("type", sent ? 2 : 1);
                    message.put("read", sent ? 1 : 0);
                    message.put("seen", sent ? 1 : 0);
                    message.put("status", sent ? 32 : -1);
                    message.put("creator", creator);
                    long row = database.insertOrThrow("sms", null, message);
                    database.execSQL("INSERT INTO words(_id,index_text,source_id,table_to_use) VALUES (?,?,?,1)",
                        new Object[]{row, body, row});
                }
                database.setTransactionSuccessful();
                return !report && previous != 0 ? "duplicate" : "stored";
            } finally {
                database.endTransaction();
            }
        }
    }

    private static long thread(SQLiteDatabase database, String address, long now) {
        long contact = find(database, "SELECT _id FROM canonical_addresses WHERE address=? COLLATE NOCASE ORDER BY _id LIMIT 1", address);
        if (contact == 0) {
            ContentValues value = new ContentValues();
            value.put("address", address);
            contact = database.insertOrThrow("canonical_addresses", null, value);
        }
        String recipients = Long.toString(contact);
        long result = find(database, "SELECT _id FROM threads WHERE recipient_ids=? ORDER BY _id LIMIT 1", recipients);
        if (result != 0) return result;
        ContentValues value = new ContentValues();
        value.put("recipient_ids", recipients);
        value.put("date", now);
        return database.insertOrThrow("threads", null, value);
    }

    private static long find(SQLiteDatabase database, String query, String... args) {
        try (Cursor cursor = database.rawQuery(query, args)) {
            return cursor.moveToFirst() ? cursor.getLong(0) : 0;
        }
    }
}
