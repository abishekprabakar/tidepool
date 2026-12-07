// SHA-256 compression core: one round per clock, message schedule computed
// on the fly with a 16-word shift register (FIPS 180-4, section 6.2.2).
//
// Protocol:
//   * Drive block[511:0] (W0 in bits [511:480]) and pulse start for one cycle.
//   * If init is high in the start cycle the state is reloaded with H(0) first
//     (first block of a message); otherwise the previous digest is chained.
//   * busy is high while the block is being processed. done pulses for one
//     cycle when digest[255:0] (H0 in bits [255:224]) becomes valid.
//   * Latency from the start pulse to the done pulse is 66 cycles
//     (1 load + 64 rounds + 1 finalize); confirmed by the cocotb test.
`default_nettype none
module sha256_core (
    input  wire         clk,
    input  wire         rst_n,
    input  wire         start,
    input  wire         init,
    input  wire [511:0] block,
    output reg          busy,
    output reg          done,
    output wire [255:0] digest
);
    localparam [255:0] H_INIT = {
        32'h6a09e667, 32'hbb67ae85, 32'h3c6ef372, 32'ha54ff53a,
        32'h510e527f, 32'h9b05688c, 32'h1f83d9ab, 32'h5be0cd19
    };

    function [31:0] rotr(input [31:0] x, input integer n);
        rotr = (x >> n) | (x << (32 - n));
    endfunction

    function [31:0] bsig0(input [31:0] x); bsig0 = rotr(x, 2) ^ rotr(x, 13) ^ rotr(x, 22); endfunction
    function [31:0] bsig1(input [31:0] x); bsig1 = rotr(x, 6) ^ rotr(x, 11) ^ rotr(x, 25); endfunction
    function [31:0] ssig0(input [31:0] x); ssig0 = rotr(x, 7) ^ rotr(x, 18) ^ (x >> 3); endfunction
    function [31:0] ssig1(input [31:0] x); ssig1 = rotr(x, 17) ^ rotr(x, 19) ^ (x >> 10); endfunction
    function [31:0] ch(input [31:0] x, input [31:0] y, input [31:0] z);  ch  = (x & y) ^ (~x & z); endfunction
    function [31:0] maj(input [31:0] x, input [31:0] y, input [31:0] z); maj = (x & y) ^ (x & z) ^ (y & z); endfunction

    function [31:0] K(input [5:0] t);
        case (t)
            6'd00: K = 32'h428a2f98; 6'd01: K = 32'h71374491; 6'd02: K = 32'hb5c0fbcf; 6'd03: K = 32'he9b5dba5;
            6'd04: K = 32'h3956c25b; 6'd05: K = 32'h59f111f1; 6'd06: K = 32'h923f82a4; 6'd07: K = 32'hab1c5ed5;
            6'd08: K = 32'hd807aa98; 6'd09: K = 32'h12835b01; 6'd10: K = 32'h243185be; 6'd11: K = 32'h550c7dc3;
            6'd12: K = 32'h72be5d74; 6'd13: K = 32'h80deb1fe; 6'd14: K = 32'h9bdc06a7; 6'd15: K = 32'hc19bf174;
            6'd16: K = 32'he49b69c1; 6'd17: K = 32'hefbe4786; 6'd18: K = 32'h0fc19dc6; 6'd19: K = 32'h240ca1cc;
            6'd20: K = 32'h2de92c6f; 6'd21: K = 32'h4a7484aa; 6'd22: K = 32'h5cb0a9dc; 6'd23: K = 32'h76f988da;
            6'd24: K = 32'h983e5152; 6'd25: K = 32'ha831c66d; 6'd26: K = 32'hb00327c8; 6'd27: K = 32'hbf597fc7;
            6'd28: K = 32'hc6e00bf3; 6'd29: K = 32'hd5a79147; 6'd30: K = 32'h06ca6351; 6'd31: K = 32'h14292967;
            6'd32: K = 32'h27b70a85; 6'd33: K = 32'h2e1b2138; 6'd34: K = 32'h4d2c6dfc; 6'd35: K = 32'h53380d13;
            6'd36: K = 32'h650a7354; 6'd37: K = 32'h766a0abb; 6'd38: K = 32'h81c2c92e; 6'd39: K = 32'h92722c85;
            6'd40: K = 32'ha2bfe8a1; 6'd41: K = 32'ha81a664b; 6'd42: K = 32'hc24b8b70; 6'd43: K = 32'hc76c51a3;
            6'd44: K = 32'hd192e819; 6'd45: K = 32'hd6990624; 6'd46: K = 32'hf40e3585; 6'd47: K = 32'h106aa070;
            6'd48: K = 32'h19a4c116; 6'd49: K = 32'h1e376c08; 6'd50: K = 32'h2748774c; 6'd51: K = 32'h34b0bcb5;
            6'd52: K = 32'h391c0cb3; 6'd53: K = 32'h4ed8aa4a; 6'd54: K = 32'h5b9cca4f; 6'd55: K = 32'h682e6ff3;
            6'd56: K = 32'h748f82ee; 6'd57: K = 32'h78a5636f; 6'd58: K = 32'h84c87814; 6'd59: K = 32'h8cc70208;
            6'd60: K = 32'h90befffa; 6'd61: K = 32'ha4506ceb; 6'd62: K = 32'hbef9a3f7; 6'd63: K = 32'hc67178f2;
        endcase
    endfunction

    // Hash state H0..H7 and working variables a..h.
    reg [31:0] hs [0:7];
    reg [31:0] a, b, c, d, e, f, g, h;
    // Message schedule window: W[0] is W(t), W[15] is W(t+15).
    reg [31:0] W [0:15];
    reg [5:0]  t;

    localparam [1:0] S_IDLE = 2'd0, S_ROUND = 2'd1, S_FINAL = 2'd2;
    reg [1:0] state;

    wire [31:0] T1 = h + bsig1(e) + ch(e, f, g) + K(t) + W[0];
    wire [31:0] T2 = bsig0(a) + maj(a, b, c);
    wire [31:0] W_next = ssig1(W[14]) + W[9] + ssig0(W[1]) + W[0];

    assign digest = {hs[0], hs[1], hs[2], hs[3], hs[4], hs[5], hs[6], hs[7]};

    integer i;
    always @(posedge clk) begin
        if (!rst_n) begin
            state <= S_IDLE;
            busy  <= 1'b0;
            done  <= 1'b0;
            t     <= 6'd0;
            for (i = 0; i < 8; i = i + 1) hs[i] <= H_INIT[(7 - i) * 32 +: 32];
            {a, b, c, d, e, f, g, h} <= 256'd0;
            for (i = 0; i < 16; i = i + 1) W[i] <= 32'd0;
        end else begin
            done <= 1'b0;
            case (state)
                S_IDLE: begin
                    if (start) begin
                        // Load working variables from H(0) or the chained state.
                        if (init) begin
                            {a, b, c, d, e, f, g, h} <= H_INIT;
                            for (i = 0; i < 8; i = i + 1) hs[i] <= H_INIT[(7 - i) * 32 +: 32];
                        end else begin
                            {a, b, c, d, e, f, g, h} <= {hs[0], hs[1], hs[2], hs[3], hs[4], hs[5], hs[6], hs[7]};
                        end
                        for (i = 0; i < 16; i = i + 1) W[i] <= block[(15 - i) * 32 +: 32];
                        t     <= 6'd0;
                        busy  <= 1'b1;
                        state <= S_ROUND;
                    end
                end
                S_ROUND: begin
                    h <= g; g <= f; f <= e; e <= d + T1;
                    d <= c; c <= b; b <= a; a <= T1 + T2;
                    for (i = 0; i < 15; i = i + 1) W[i] <= W[i + 1];
                    W[15] <= W_next;
                    t <= t + 6'd1;
                    if (t == 6'd63) state <= S_FINAL;
                end
                S_FINAL: begin
                    hs[0] <= hs[0] + a; hs[1] <= hs[1] + b; hs[2] <= hs[2] + c; hs[3] <= hs[3] + d;
                    hs[4] <= hs[4] + e; hs[5] <= hs[5] + f; hs[6] <= hs[6] + g; hs[7] <= hs[7] + h;
                    busy  <= 1'b0;
                    done  <= 1'b1;
                    state <= S_IDLE;
                end
                default: state <= S_IDLE;
            endcase
        end
    end
endmodule
`default_nettype wire
